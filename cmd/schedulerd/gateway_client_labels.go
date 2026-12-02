package main

// SCHED-GAP-17097: log-safe labels for the two inputs that decide whether a
// gateway client can exist at all. They never print the credential — only
// whether one was supplied — because gateway boot lines go to a journal that
// operators paste into issues.

// presenceLabel reports whether a configured value is present, without echoing it.
func presenceLabel(v string) string {
	if v == "" {
		return "MISSING"
	}
	return "present"
}

// keySourceLabel names where the gateway key came from: the flag/env default
// (API_SERVER_KEY) or nothing at all.
func keySourceLabel(v string) string {
	if v == "" {
		return "unset (no --gateway-key / API_SERVER_KEY)"
	}
	return "present (--gateway-key or API_SERVER_KEY)"
}
