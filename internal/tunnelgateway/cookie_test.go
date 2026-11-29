package tunnelgateway

import (
	"slices"
	"testing"
)

// A tunnel's cookie stays on its own address: every spelling of Domain a
// browser honours is dropped, and nothing else is.
func TestStripCookieDomainDropsEverySpelling(t *testing.T) {
	for _, attr := range []string{"Domain=.repogo.dev", "domain=repogo.dev", " Domain =.repogo.dev", "DOMAIN\t= repogo.dev", "Domain"} {
		got := stripCookieDomain([]string{"Set-Cookie: sid=1;" + attr + "; Path=/; HttpOnly"})
		if want := []string{"Set-Cookie: sid=1; Path=/; HttpOnly"}; !slices.Equal(got, want) {
			t.Errorf("%q: got %q, want %q", attr, got, want)
		}
	}
	kept := []string{"Content-Type: text/html", "Set-Cookie: domainish=1; Path=/"}
	if got := stripCookieDomain(kept); !slices.Equal(got, kept) {
		t.Errorf("got %q, want %q", got, kept)
	}
}
