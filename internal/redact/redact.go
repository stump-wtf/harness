// Package redact strips credentials from values the daemon keeps. It is for
// the one field of a record that a user can fill with a secret without
// meaning to: a remote URL, which git accepts with a token in it.
//
// Governing: SPEC-0007 REQ "Session Git Provenance" (scenario "Credentials
// never enter the record").
//
// @joestump-agent 01/01/2027 - Added with the provenance sampler (harness#1041).
package redact

import "strings"

// URL returns raw without userinfo: everything a remote URL carries before
// the "@" of its authority is dropped, be it a user, a token or a
// user:token pair, and whether the value is a URL (https://…) or scp-like
// (git@host:path). Only the authority is examined, so an "@" in a path, a
// query or a local path stays. Nothing is parsed: a URL with a bad escape in
// its userinfo fails url.Parse, and echoing what it could not parse is the
// one leak that matters. The result is trimmed.
func URL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	// A URL's authority runs from after "//" to the first "/", "?" or "#".
	if i := strings.Index(raw, "://"); i >= 0 {
		start := i + 3
		end := len(raw)
		if j := strings.IndexAny(raw[start:], "/?#"); j >= 0 {
			end = start + j
		}
		if at := strings.LastIndex(raw[start:end], "@"); at >= 0 {
			return raw[:start] + raw[start+at+1:]
		}
		return raw
	}
	// scp-like (user@host:path) has no scheme; its user part ends before
	// the first "/", if there is one.
	authority := raw
	if j := strings.IndexByte(raw, '/'); j >= 0 {
		authority = raw[:j]
	}
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		return raw[at+1:]
	}
	return raw
}
