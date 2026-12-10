package auth

import internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"

// CUSTOM (cpamc-custom)
func (a *Auth) AgyProxyOnly() bool {
	if a == nil || a.Provider != "antigravity" {
		return false
	}
	proxyOnly, _ := a.Metadata["agy_proxy_only"].(bool)
	return proxyOnly
}

// AgyProxyOnlyBlocks reports whether cpamc must not send model through this account.
// An agy-only account serves agy through the HTTPS proxy and Google image models here.
func (a *Auth) AgyProxyOnlyBlocks(model string) bool {
	if !a.AgyProxyOnly() {
		return false
	}
	return !internalconfig.IsGoogleImageModel(model)
}
