package grok

import (
	"regexp"
	"strings"

	"github.com/repogoapp/host/internal/clilogin"
)

// `grok login --device-code` prints xAI's device page with the code in its
// query, then the code on a line of its own, and waits for the browser.
var (
	devicePage = regexp.MustCompile(`https://accounts\.x\.ai/\S*device\S*`)
	deviceCode = regexp.MustCompile(`^[A-Z0-9]{4,}-[A-Z0-9]{4,}$`)
)

// loginLine reads the sign-in's output until it has the page and its code.
func loginLine(line string, c *clilogin.Code) bool {
	if u := devicePage.FindString(line); u != "" {
		c.URL = u
	}
	if code := strings.TrimSpace(line); deviceCode.MatchString(code) {
		c.UserCode = code
	}
	return c.URL != "" && c.UserCode != ""
}
