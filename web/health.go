package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// What a request says about whether its site works. The server counts these,
// by host, and closes a host to the session that fails several times in a row
// (store/sitehealth.go); here they are only told apart. A host and not the
// whole site, since a site that works has names below it that never answer.

// Outcome is what one request showed of the host it went to. "" shows
// nothing: it was refused, stopped, the name does not exist, its certificate
// is not trusted, or the site said "too many requests" (429).
type Outcome string

const (
	// OutcomeOK: the site answered, with a status below 500.
	OutcomeOK Outcome = "ok"
	// OutcomeError: it answered with a server error, 500 or above.
	OutcomeError Outcome = "server error"
	// OutcomeDown: no connection, or no answer in time.
	OutcomeDown Outcome = "down"
	// OutcomeConnected: a command's connection was made. What the site
	// answered over it is not known, so it does not make up for a server
	// error.
	OutcomeConnected Outcome = "connected"
)

// Failure reports whether the outcome counts towards closing a site.
func (o Outcome) Failure() bool { return o == OutcomeError || o == OutcomeDown }

func outcomeOf(status int, down bool) Outcome {
	switch {
	case down:
		return OutcomeDown
	case status == 0, status == http.StatusTooManyRequests:
		return ""
	case status >= 500:
		return OutcomeError
	}
	return OutcomeOK
}

// Outcome is what the fetch showed of FinalHost.
func (p Page) Outcome() Outcome { return outcomeOf(p.Status, p.Down) }

// FinalHost is the host last asked, where redirects led.
func (p Page) FinalHost() string {
	if h := HostOf(p.FinalURL); h != "" {
		return h
	}
	return HostOf(p.URL)
}

// HostOf is the host of an address, "" when it names none.
func HostOf(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return Host(u.Hostname())
}

// Outcome is what the check showed of the host. Most answer http only to send
// their visitors to https: then https alone counts.
func (r HostReport) Outcome() Outcome {
	secure, plain := outcomeOf(r.HTTPS.Status, r.HTTPS.Down), outcomeOf(r.HTTP.Status, r.HTTP.Down)
	if secure == OutcomeOK || secure == OutcomeError || r.ToHTTPS || plain == "" || plain == OutcomeDown {
		return secure
	}
	return plain // it answers, over http only
}

// siteDown reports whether an error of a request is the site's: no connection
// or no answer in time. That a name could not be looked up is not, since it
// may well be the resolver.
func siteDown(err error) bool {
	var no *refusal
	var dns *net.DNSError
	if err == nil || errors.As(err, &no) || errors.As(err, &dns) || errors.Is(err, context.Canceled) {
		return false
	}
	var op *net.OpError
	var timeout net.Error
	return errors.As(err, &op) || errors.As(err, &timeout) && timeout.Timeout() || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET)
}

// SiteOf is the site a host belongs to: the longest of sites that covers it,
// or the host itself.
func SiteOf(host string, sites []string) string {
	host = Host(host)
	best := ""
	for _, s := range sites {
		if len(s) > len(best) && Covered(host, []string{s}) {
			best = s
		}
	}
	return cmpOr(best, host)
}

// ClosedText is the fact about a host closed to the session.
func ClosedText(host string, failures int, since time.Time) string {
	return fmt.Sprintf("%s has failed %d times in a row since %s and is closed for this session: report it as down and go on without it", host, failures, Clock(since))
}

// SpentText is the fact about a task that has made all its requests to a site.
func SpentText(site string, most int) string {
	return fmt.Sprintf("this task has made all of its %d requests to %s; go on without more of them, and say in your result what is missing", most, site)
}

// Clock is a time of day as agents are told it.
func Clock(t time.Time) string { return t.UTC().Format("15:04") + " UTC" }

// MaxRetryAfter is the longest wait passed on from a site that asks for one.
const MaxRetryAfter = 10 * time.Minute

// retryAfter reads the header of that name: seconds, or a date.
func retryAfter(h http.Header, now time.Time) int {
	v := strings.TrimSpace(h.Get("Retry-After"))
	n, err := strconv.Atoi(v)
	if err != nil {
		at, err := http.ParseTime(v)
		if err != nil {
			return 0
		}
		n = int(at.Sub(now).Seconds() + 0.5)
	}
	return max(min(n, int(MaxRetryAfter/time.Second)), 0)
}
