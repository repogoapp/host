package antigravity

import (
	"context"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/clilogin"
	"github.com/repogoapp/host/internal/clitool"
)

// googleSignIn is the page `agy acp --login` prints; it redirects to
// antigravity.google, which shows the code to paste back.
var googleSignIn = regexp.MustCompile(`https://accounts\.google\.com/\S+`)

// loginLine reads the sign-in's output for its page.
func loginLine(line string, c *clilogin.Code) bool {
	if u := googleSignIn.FindString(line); u != "" {
		c.URL = u
	}
	return c.URL != ""
}

// statusTTL is how long a sign-in check stands; a sign-in clears it at once.
const statusTTL = 5 * time.Minute

// statusTimeout bounds one check; agy unpacks itself on every start.
const statusTimeout = 30 * time.Second

// signIn caches whether agy is signed in. agy keeps its credentials in the
// system keychain; `agy login --status` reads them, exits 0 when signed in and
// 1 when not, and never opens a browser. Asking any other command instead
// (`agy models`, `agy -p`) starts a session that opens Google's sign-in page
// when its token doesn't refresh.
type signIn struct {
	mu      sync.Mutex
	at      time.Time
	authed  bool
	account *clitool.Account
}

func (s *signIn) probe(ctx context.Context, path string) (bool, string, *clitool.Account) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Since(s.at) < statusTTL {
		return s.authed, "status", s.account
	}
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "login", "--status").Output()
	if ctx.Err() != nil {
		// A check that didn't finish says nothing; keep the last answer.
		return s.authed, "status", s.account
	}
	email, ok := signedInAs(string(out))
	s.authed, s.at = err == nil && ok, time.Now()
	s.account = nil
	if s.authed && email != "" {
		s.account = &clitool.Account{Email: clitool.MaskEmail(email)}
	}
	return s.authed, "status", s.account
}

func (s *signIn) clear() {
	s.mu.Lock()
	s.at = time.Time{}
	s.mu.Unlock()
}

// signedInAs reads `agy login --status`: "Signed in as a@b.com (Google
// OAuth)." when signed in, with the account's email.
func signedInAs(out string) (email string, ok bool) {
	for _, line := range strings.Split(out, "\n") {
		rest, found := strings.CutPrefix(strings.TrimSpace(line), "Signed in as ")
		if !found {
			continue
		}
		email, _, _ = strings.Cut(rest, " ")
		return strings.TrimSuffix(email, "."), true
	}
	return "", false
}
