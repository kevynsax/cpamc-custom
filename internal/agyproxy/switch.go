package agyproxy

// CUSTOM (cpamc-custom): when the account in use runs out of Gemini quota, move the client to
// the agy-only account with Gemini quota left whose weekly window resets soonest.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const defaultLoadURL = "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist"

// accountOverride is the account a client uses instead of its granted one.
type accountOverride struct {
	AccountID string
	Project   string
}

// loadRequest is the last loadCodeAssist call a client made; it is replayed for other accounts.
type loadRequest struct {
	URL       url.URL
	Body      []byte
	UserAgent string
}

// geminiQuota is an account's Gemini quota state.
type geminiQuota struct {
	AccountID   string
	Project     string
	Available   bool
	WeeklyReset time.Time
}

func (p *Proxy) forward(r *http.Request, target url.URL, body []byte, client config.GoogleAccountClient) (*http.Response, error) {
	if !strings.HasSuffix(target.Host, "cloudcode-pa.googleapis.com") {
		response, errTrip := p.send(r, target, body, accountOverride{})
		return response, errTrip
	}
	if strings.HasSuffix(target.Path, ":loadCodeAssist") {
		userAgent := r.Header.Get("User-Agent")
		load := loadRequest{URL: target, Body: body, UserAgent: userAgent}
		p.mu.Lock()
		p.loads[client.Name] = load
		p.mu.Unlock()
	}
	p.mu.Lock()
	override := p.active[client.Name]
	p.mu.Unlock()
	response, errTrip := p.send(r, target, body, override)
	if errTrip != nil || response.StatusCode != http.StatusTooManyRequests {
		return response, errTrip
	}
	ctx := r.Context()
	if !p.switchAccount(ctx, client, override.AccountID) {
		return response, nil
	}
	if errClose := response.Body.Close(); errClose != nil {
		log.Debug("agy proxy: quota response closed")
	}
	p.mu.Lock()
	next := p.active[client.Name]
	p.mu.Unlock()
	retried, errRetry := p.send(r, target, body, next)
	return retried, errRetry
}

func (p *Proxy) send(r *http.Request, target url.URL, body []byte, override accountOverride) (*http.Response, error) {
	ctx := r.Context()
	out := r.Clone(ctx)
	out.URL = &target
	out.RequestURI = ""
	payload := body
	if override.AccountID != "" {
		payload = p.applyOverride(out, body, override)
	}
	if r.Body != nil {
		reader := bytes.NewReader(payload)
		out.Body = io.NopCloser(reader)
		out.ContentLength = int64(len(payload))
	}
	out.Header.Del("Proxy-Authorization")
	if _, present := out.Header["User-Agent"]; !present {
		out.Header["User-Agent"] = nil
	}
	response, errTrip := p.transport.RoundTrip(out)
	return response, errTrip
}

// applyOverride puts the override account's token on the request and its project in the body.
func (p *Proxy) applyOverride(out *http.Request, body []byte, override accountOverride) []byte {
	account, ok := p.manager.GetByID(override.AccountID)
	if !ok {
		return body
	}
	token, _, valid := accessToken(account)
	if !valid {
		return body
	}
	out.Header.Set("Authorization", "Bearer "+token)
	project := ojson.GetBytes(body, "project")
	if out.Header.Get("Content-Encoding") != "" || project.Type != ojson.String || override.Project == "" {
		return body
	}
	doc := ojson.NewDoc(body)
	if errSet := doc.Set("project", override.Project); errSet != nil {
		return body
	}
	return doc.Bytes()
}

// switchAccount moves the client off failingID when that account's Gemini quota is used up.
// It reports whether the request should be sent again.
func (p *Proxy) switchAccount(ctx context.Context, client config.GoogleAccountClient, failingID string) bool {
	p.switching.Lock()
	defer p.switching.Unlock()
	p.mu.Lock()
	granted := ""
	for _, value := range p.grants {
		if value.Client == client.Name {
			granted = value.AccountID
		}
	}
	current := p.active[client.Name]
	load, captured := p.loads[client.Name]
	p.mu.Unlock()
	if !captured {
		defaultURL, _ := url.Parse(defaultLoadURL)
		load = loadRequest{URL: *defaultURL, Body: []byte(`{"metadata":{"ideType":"ANTIGRAVITY"}}`)}
	}
	if failingID == "" {
		failingID = granted
	}
	currentID := current.AccountID
	if currentID == "" {
		currentID = granted
	}
	if currentID != failingID {
		return true
	}
	failing, ok := p.manager.GetByID(failingID)
	if !ok {
		return false
	}
	failingQuota, errQuota := p.geminiQuota(ctx, failing, load)
	if errQuota != nil {
		log.WithError(errQuota).Warn("agy proxy: Gemini quota check failed")
		return false
	}
	if failingQuota.Available {
		return false
	}
	candidates := make([]geminiQuota, 0)
	accounts := p.manager.List()
	for _, account := range accounts {
		if !account.AgyProxyOnly() || account.ID == failingID {
			continue
		}
		quota, errCandidate := p.geminiQuota(ctx, account, load)
		if errCandidate != nil {
			log.WithError(errCandidate).Warnf("agy proxy: Gemini quota check failed for %s", account.ID)
			continue
		}
		if quota.Available {
			candidates = append(candidates, quota)
		}
	}
	if len(candidates) == 0 {
		log.Warnf("agy proxy: %s is out of Gemini quota and no other account has any left", failingID)
		return false
	}
	slices.SortFunc(candidates, compareWeeklyReset)
	chosen := candidates[0]
	resetText := chosen.WeeklyReset.Format(time.RFC3339)
	p.mu.Lock()
	if chosen.AccountID == granted {
		delete(p.active, client.Name)
	} else {
		p.active[client.Name] = accountOverride{AccountID: chosen.AccountID, Project: chosen.Project}
	}
	p.mu.Unlock()
	log.Infof("agy proxy: client %s moved from %s to %s (Gemini weekly reset %s)", client.Name, failingID, chosen.AccountID, resetText)
	return true
}

// compareWeeklyReset orders the soonest weekly reset first and unknown resets last.
func compareWeeklyReset(left, right geminiQuota) int {
	if left.WeeklyReset.IsZero() != right.WeeklyReset.IsZero() {
		if left.WeeklyReset.IsZero() {
			return 1
		}
		return -1
	}
	return left.WeeklyReset.Compare(right.WeeklyReset)
}

func (p *Proxy) geminiQuota(ctx context.Context, account *auth.Auth, load loadRequest) (geminiQuota, error) {
	token, _, valid := accessToken(account)
	if !valid {
		return geminiQuota{}, fmt.Errorf("account %s has no usable access token", account.ID)
	}
	loaded, errLoad := p.cloudCodePost(ctx, load.URL, token, load.UserAgent, load.Body)
	if errLoad != nil {
		return geminiQuota{}, errLoad
	}
	projectResult := ojson.GetBytes(loaded, "cloudaicompanionProject")
	project := projectResult.String()
	if projectResult.IsObject() {
		idResult := projectResult.Get("id")
		project = idResult.String()
	}
	request := ojson.NewDocString("{}")
	if errSet := request.Set("project", project); errSet != nil {
		return geminiQuota{}, errSet
	}
	summaryURL := load.URL
	summaryURL.Path = "/v1internal:retrieveUserQuotaSummary"
	requestBody := request.Bytes()
	summary, errSummary := p.cloudCodePost(ctx, summaryURL, token, load.UserAgent, requestBody)
	if errSummary != nil {
		return geminiQuota{}, errSummary
	}
	quota := geminiQuota{AccountID: account.ID, Project: project}
	fiveHour, weekly := false, false
	groups := ojson.GetBytes(summary, "groups")
	for _, group := range groups.Array() {
		buckets := group.Get("buckets")
		for _, bucket := range buckets.Array() {
			bucketID := bucket.Get("bucketId")
			fraction := bucket.Get("remainingFraction")
			switch bucketID.String() {
			case "gemini-5h":
				fiveHour = fraction.Float() > 0
			case "gemini-weekly":
				weekly = fraction.Float() > 0
				reset := bucket.Get("resetTime")
				quota.WeeklyReset = reset.Time()
			}
		}
	}
	quota.Available = fiveHour && weekly
	return quota, nil
}

func (p *Proxy) cloudCodePost(ctx context.Context, target url.URL, token, userAgent string, body []byte) ([]byte, error) {
	reader := bytes.NewReader(body)
	request, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), reader)
	if errRequest != nil {
		return nil, errRequest
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	request.Header["User-Agent"] = []string{userAgent}
	if userAgent == "" {
		request.Header["User-Agent"] = nil
	}
	response, errTrip := p.transport.RoundTrip(request)
	if errTrip != nil {
		return nil, errTrip
	}
	defer func() {
		if errClose := response.Body.Close(); errClose != nil {
			log.Debug("agy proxy: quota response closed")
		}
	}()
	data, errRead := io.ReadAll(response.Body)
	if errRead != nil {
		return nil, errRead
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s returned %d", target.Path, response.StatusCode)
	}
	return data, nil
}
