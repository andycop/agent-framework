// Package web fetches pages of named public websites for a board session's
// agents, and makes readable text of them.
//
// A session lists the sites its team may read (Settings). The rule is
// enforced outside the job that asks: the server checks a request against
// the session's own record, and a Fetcher, which alone has a network that
// reaches the internet, checks every address again on every hop. In a
// container the fetcher is a process of its own (cmd/affwd -fetch), reached
// through Remote; otherwise the server fetches itself. See
// docs/job-isolation.md.
package web

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"
)

// Settings are a session's web settings: the key "web" of its stored
// configuration (board.Config).
type Settings struct {
	// Sites are the hosts the team may read, each with its subdomains. Empty
	// means the session has no web fetch.
	Sites []string `json:"sites,omitempty"`
	// MaxFetches is how many requests the session may make in all; 0 means
	// DefaultMaxFetches.
	MaxFetches int `json:"max_fetches,omitempty"`
	// MaxLookups is how many names the session may look up in all; 0 means
	// DefaultMaxLookups.
	MaxLookups int `json:"max_lookups,omitempty"`
	// Delay is the least time between two requests to one site, whoever of
	// the session makes them, web_fetch and commands together.
	Delay Delay `json:"site_delay_seconds,omitzero"`
	// SiteFailures is how many failures in a row close a host to the
	// session; 0 means DefaultSiteFailures.
	SiteFailures int `json:"site_failures,omitempty"`
	// MaxSiteRequests is how many requests one task may make to one site,
	// fetches, checked hosts and connections of commands together; 0 means
	// DefaultSiteRequests.
	MaxSiteRequests int `json:"max_site_requests_per_task,omitempty"`
	// TimeoutSeconds is how long one page may take; 0: FetchTime.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
}

const (
	// DefaultMaxFetches is a session's limit when it sets none.
	DefaultMaxFetches = 200
	// MaxFetchesCeiling is the most a session may ask for.
	MaxFetchesCeiling = 2000
	// DefaultMaxLookups and MaxLookupsCeiling are the same of names looked up.
	DefaultMaxLookups = 2000
	MaxLookupsCeiling = 20_000
	// DefaultSiteFailures and SiteFailuresCeiling are the same of failures in
	// a row, and those below of a task's requests to one site.
	DefaultSiteFailures = 5
	SiteFailuresCeiling = 100
	DefaultSiteRequests = 40
	SiteRequestsCeiling = 2000
	// MaxSites is how many sites one session may list.
	MaxSites = 50
	// MaxTimeout is the longest a session may let one page take.
	MaxTimeout = 120 * time.Second
)

// Timeout is how long one page may take.
func (s Settings) Timeout() time.Duration {
	if s.TimeoutSeconds <= 0 {
		return FetchTime
	}
	return min(time.Duration(s.TimeoutSeconds)*time.Second, MaxTimeout)
}

// Longest is the longest one fetch takes, with the time it waits for its
// turn.
func (s Settings) Longest() time.Duration { return s.Timeout() + turnTime(s.Delay.longest()) }

// Most is the session's limit on fetches.
func (s Settings) Most() int {
	if s.MaxFetches <= 0 {
		return DefaultMaxFetches
	}
	return min(s.MaxFetches, MaxFetchesCeiling)
}

// Lookups is the session's limit on names looked up.
func (s Settings) Lookups() int {
	if s.MaxLookups <= 0 {
		return DefaultMaxLookups
	}
	return min(s.MaxLookups, MaxLookupsCeiling)
}

// Failures is how many failures in a row close a host.
func (s Settings) Failures() int {
	if s.SiteFailures <= 0 {
		return DefaultSiteFailures
	}
	return min(s.SiteFailures, SiteFailuresCeiling)
}

// PerTask is how many requests a task may make to one site.
func (s Settings) PerTask() int {
	if s.MaxSiteRequests <= 0 {
		return DefaultSiteRequests
	}
	return min(s.MaxSiteRequests, SiteRequestsCeiling)
}

// Check validates the settings: each site a host name (CheckSite), none
// twice, and a limit within bounds.
func (s Settings) Check() error {
	if len(s.Sites) > MaxSites {
		return fmt.Errorf("%d sites; at most %d", len(s.Sites), MaxSites)
	}
	for i, h := range s.Sites {
		if err := CheckSite(h); err != nil {
			return err
		}
		if slices.Contains(s.Sites[:i], h) {
			return fmt.Errorf("the site %s is listed twice", h)
		}
	}
	if s.MaxFetches < 0 || s.MaxFetches > MaxFetchesCeiling {
		return fmt.Errorf("max_fetches %d; it must be 0 (the default, %d) to %d", s.MaxFetches, DefaultMaxFetches, MaxFetchesCeiling)
	}
	if s.MaxLookups < 0 || s.MaxLookups > MaxLookupsCeiling {
		return fmt.Errorf("max_lookups %d; it must be 0 (the default, %d) to %d", s.MaxLookups, DefaultMaxLookups, MaxLookupsCeiling)
	}
	if s.SiteFailures < 0 || s.SiteFailures > SiteFailuresCeiling {
		return fmt.Errorf("site_failures %d; it must be 0 (the default, %d) to %d", s.SiteFailures, DefaultSiteFailures, SiteFailuresCeiling)
	}
	if s.MaxSiteRequests < 0 || s.MaxSiteRequests > SiteRequestsCeiling {
		return fmt.Errorf("max_site_requests_per_task %d; it must be 0 (the default, %d) to %d", s.MaxSiteRequests, DefaultSiteRequests, SiteRequestsCeiling)
	}
	if most := int(MaxTimeout / time.Second); s.TimeoutSeconds < 0 || s.TimeoutSeconds > most {
		return fmt.Errorf("timeout_seconds %d; it must be 0 (the default, %d) to %d", s.TimeoutSeconds, int(FetchTime/time.Second), most)
	}
	if err := s.Delay.Check(); err != nil {
		return fmt.Errorf("site_delay_seconds: %w", err)
	}
	return nil
}

// CheckSite reports what is wrong with a site's name: it is a lower-case
// host name with at least one dot, and nothing else.
func CheckSite(h string) error {
	bad := func(why string) error {
		return fmt.Errorf("%q is not a site: %s (write the host name alone, such as example.org)", clip(h, 100), why)
	}
	switch {
	case h == "":
		return errors.New("a site's name is empty")
	case strings.Contains(h, "://"):
		return bad("it has a scheme")
	case strings.Contains(h, "*"):
		return bad("no wildcards; a site covers its subdomains already")
	case isAddress(h):
		return bad("it is an address, not a name")
	case strings.Contains(h, "/"):
		return bad("it has a path")
	case strings.Contains(h, ":"):
		return bad("it has a port")
	case h != strings.ToLower(h):
		return bad("use lower case")
	case len(h) > 253:
		return bad("it is too long")
	}
	labels := strings.Split(h, ".")
	if len(labels) < 2 {
		return bad("it has no dot")
	}
	for _, l := range labels {
		if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return bad("it is not a host name")
		}
		for _, c := range []byte(l) {
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return bad("only letters a to z, digits, hyphens and dots; an international name is written in its xn-- form")
			}
		}
	}
	// A name whose last part is a number is an address in one of its other
	// spellings (127.1, 0x7f.1): no top-level domain is one.
	if last := labels[len(labels)-1]; last[0] >= '0' && last[0] <= '9' {
		return bad("it is an address, not a name")
	}
	return nil
}

// isAddress reports whether h is an IP address as a URL or a person would
// write it.
func isAddress(h string) bool {
	_, err := netip.ParseAddr(strings.Trim(h, "[]"))
	return err == nil
}

// Host is a host name as it is compared: lower case, without a final dot.
func Host(h string) string { return strings.TrimSuffix(strings.ToLower(h), ".") }

// Covered reports whether host is one of sites or a subdomain of one.
func Covered(host string, sites []string) bool {
	host = Host(host)
	for _, s := range sites {
		if s != "" && (host == s || strings.HasSuffix(host, "."+s)) {
			return true
		}
	}
	return false
}

// clip cuts s to n bytes at most, on a character's edge.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "..."
}
