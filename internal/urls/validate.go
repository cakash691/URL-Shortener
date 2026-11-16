package urls

import (
	"fmt"
	"net/url"
	"strings"
)

// maxURLLength matches the longest URL that every major browser handles.
const maxURLLength = 2048

// ValidationError explains why input was rejected. Handlers turn it into
// a 400 response with Message shown to the client.
type ValidationError struct {
	Message string
}

func (e *ValidationError) Error() string { return e.Message }

func invalid(format string, args ...any) error {
	return &ValidationError{Message: fmt.Sprintf(format, args...)}
}

// validateLongURL checks that raw is a URL worth redirecting to and returns
// it with surrounding whitespace removed. The URL is otherwise stored exactly
// as given, because rewriting it could break the destination.
func validateLongURL(raw, selfHost string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", invalid("long_url is required")
	}
	if len(s) > maxURLLength {
		return "", invalid("long_url must be at most %d characters, got %d", maxURLLength, len(s))
	}
	// url.Parse also rejects control characters, which keeps newlines from
	// sneaking into the Location header of the redirect.
	u, err := url.Parse(s)
	if err != nil {
		return "", invalid("long_url is not a valid URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", invalid("long_url must start with http:// or https://")
	}
	if u.Hostname() == "" {
		return "", invalid("long_url must include a host, like https://example.com/page")
	}
	// https://google.com@evil.example sends you to evil.example; refusing
	// credentials in URLs blocks that phishing trick.
	if u.User != nil {
		return "", invalid("long_url must not contain a username or password")
	}
	if strings.EqualFold(u.Host, selfHost) {
		return "", invalid("long_url is already a short link from this service")
	}
	return s, nil
}
