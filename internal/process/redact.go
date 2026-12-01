package process

import "regexp"

var urlCredentials = regexp.MustCompile(`(://)[^/\s]+@`)
var urlQuery = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://[^\s"'<>?#]+)\?[^\s]*`)

// HideURLQuery removes URL query parameters, which may contain credentials.
func HideURLQuery(s string) string {
	return urlQuery.ReplaceAllString(s, "${1}?[REDACTED]")
}

// HideURLCredentials replaces the user information of URLs in command output
// (`scheme://user:password@host`), up to the last @ before the host.
func HideURLCredentials(s string) string {
	return urlCredentials.ReplaceAllString(s, "${1}[REDACTED]@")
}
