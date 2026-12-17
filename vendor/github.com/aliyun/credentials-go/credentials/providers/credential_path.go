package providers

import "strings"

// Credential path codes follow the SDK User-Agent contract. Sources: p caller
// parameters, e environment variables, j JVM system properties, s SDK profile,
// c CLI profile, i instance metadata, o OIDC file, k RSA private key file,
// h HTTP credentials URI, x external process, u unknown. Actions: f instance
// role, w OIDC exchange, r AssumeRole, l CloudSSO, v OAuth, q RSA session key,
// g opaque upstream. Types: a AK/SK, t STS, b Bearer, d ID token, oi OIDC
// identity token, y RSA key pair, z unknown.
const (
	credentialPathSourceParams   = "p"
	credentialPathSourceEnv      = "e"
	credentialPathSourceSystem   = "j"
	credentialPathSourceSDK      = "s"
	credentialPathSourceCLI      = "c"
	credentialPathSourceInstance = "i"
	credentialPathSourceOIDCFile = "o"
	credentialPathSourceRSAFile  = "k"
	credentialPathSourceURI      = "h"
	credentialPathSourceExternal = "x"
	credentialPathSourceMaterial = "m"
	credentialPathSourceUnknown  = "u"

	credentialPathActionInstanceRole = "f"
	credentialPathActionOIDC         = "w"
	credentialPathActionAssumeRole   = "r"
	credentialPathActionCloudSSO     = "l"
	credentialPathActionOAuth        = "v"
	credentialPathActionRSA          = "q"
	credentialPathActionOpaque       = "g"

	credentialPathTypeAK     = "a"
	credentialPathTypeSTS    = "t"
	credentialPathTypeBearer = "b"
	credentialPathTypeID     = "d"
	credentialPathTypeRSA    = "y"
)

func credentialPathSourceMatched(token string) bool {
	switch token {
	case "p", "e", "j", "s", "c", "i", "o", "h", "x", "m", "k", "u":
		return true
	}
	return false
}

// credentialMaterialSource reports where the material fields came from when a
// provider accepts both explicit parameters and environment fallbacks.
func credentialMaterialSource(explicit, env int) string {
	switch {
	case env == 0:
		return credentialPathSourceParams
	case explicit == 0:
		return credentialPathSourceEnv
	default:
		return credentialPathSourceMaterial
	}
}

// materialTypeCode reports the final material type that this credential
// snapshot represents. Only AK/SK and STS are represented by Credentials.
func materialTypeCode(securityToken string) string {
	if securityToken != "" {
		return credentialPathTypeSTS
	}
	return credentialPathTypeAK
}

// rewriteCredentialPathSource replaces the source of an inner path with the
// outer source, keeping the observed material and actions intact. It is used
// when a profile provider drills into another provider: the profile is the
// real origin of the material even though the inner provider read it.
func rewriteCredentialPathSource(path, source string) string {
	if path == "" {
		return ""
	}
	tokens := strings.Split(path, ",")
	if len(tokens) > 0 && credentialPathSourceMatched(tokens[0]) {
		tokens[0] = source
		return strings.Join(tokens, ",")
	}
	return source + "," + path
}

// credentialPathFromProfile attributes material passed as parameters by the
// profile reader to the profile. Preserve other sources the provider observed.
func credentialPathFromProfile(innerPath, source, securityToken string) string {
	if innerPath == "" {
		return source + "," + materialTypeCode(securityToken)
	}
	if strings.HasPrefix(innerPath, credentialPathSourceParams+",") {
		return source + innerPath[len(credentialPathSourceParams):]
	}
	return innerPath
}

// appendCredentialAction appends one action and the final credential type to
// an already ordered path, preserving duplicates.
func appendCredentialAction(path, action, typeCode string) string {
	if path == "" {
		path = credentialPathSourceUnknown
	}
	return path + "," + action + "," + typeCode
}
