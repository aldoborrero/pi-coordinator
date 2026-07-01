package pipico

import _ "embed"

//go:embed credential-helper
var credentialHelper string

//go:embed hooks/pre-push
var prePushHook string

// CredentialHelperScript returns the git credential helper body.
func CredentialHelperScript() string { return credentialHelper }

// PrePushHookScript returns the pre-push hook body.
func PrePushHookScript() string { return prePushHook }
