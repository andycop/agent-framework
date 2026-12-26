package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Delay is the least number of seconds between two requests of a session to
// one site: All for every site, or Sites for some (each with its subdomains,
// before All). Zero: nothing beyond HostEvery, which always holds. As JSON it
// is a number, or an object by site in which "*" stands for all the others.
type Delay struct {
	All   float64
	Sites map[string]float64
}

const (
	minDelay = 1.0
	// MaxDelay is the longest delay, in seconds.
	MaxDelay = 60.0
	others   = "*"
)

func (d Delay) IsZero() bool { return d.All == 0 && len(d.Sites) == 0 }

// For is the site of the session host belongs to, and the delay for it. All
// subdomains of a site share its turns.
func (d Delay) For(host string, sites []string) (site string, every time.Duration) {
	longest := func(names []string) (best string) {
		for _, s := range names {
			if len(s) > len(best) && Covered(host, []string{s}) {
				best = s
			}
		}
		return best
	}
	if s := longest(slices.Collect(maps.Keys(d.Sites))); s != "" {
		return s, seconds(d.Sites[s])
	}
	if site = longest(sites); site == "" {
		site = Host(host)
	}
	return site, seconds(d.All)
}

func seconds(s float64) time.Duration { return time.Duration(min(s, MaxDelay) * float64(time.Second)) }

func (d Delay) longest() time.Duration {
	most := d.All
	for _, s := range d.Sites {
		most = max(most, s)
	}
	return seconds(most)
}

// turnTime is how long a request may wait for its turns: long enough for a
// handful to queue at the session's delay.
func turnTime(delay time.Duration) time.Duration { return max(TurnTime, 5*delay) }

// Check reports a delay outside its bounds, or for something that is no site.
func (d Delay) Check() error {
	bad := func(s float64) error {
		if !(s >= minDelay && s <= MaxDelay) {
			return fmt.Errorf("%v; a delay is %v to %v seconds", s, minDelay, MaxDelay)
		}
		return nil
	}
	if len(d.Sites) > MaxSites {
		return fmt.Errorf("%d sites; at most %d", len(d.Sites), MaxSites)
	}
	for _, h := range slices.Sorted(maps.Keys(d.Sites)) {
		if err := errors.Join(CheckSite(h), bad(d.Sites[h])); err != nil {
			return err
		}
	}
	if d.All != 0 {
		return bad(d.All)
	}
	return nil
}

// String is the delay as ParseDelay reads it: "1" when none is set.
func (d Delay) String() string {
	num := func(s float64) string { return strconv.FormatFloat(s, 'f', -1, 64) }
	var parts []string
	if d.All != 0 || len(d.Sites) == 0 {
		parts = append(parts, num(max(d.All, minDelay)))
	}
	for _, h := range slices.Sorted(maps.Keys(d.Sites)) {
		parts = append(parts, h+"="+num(d.Sites[h]))
	}
	return strings.Join(parts, ", ")
}

// ParseDelay reads a delay as a person types it: a number of seconds for
// every site, site=seconds for one, or several of these with commas.
func ParseDelay(text string) (d Delay, err error) {
	for _, part := range strings.FieldsFunc(text, func(r rune) bool { return r == ',' || r == '\n' }) {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		site, num, one := strings.Cut(part, "=")
		if !one {
			site, num = others, part
		}
		site = strings.TrimSpace(site)
		n, err := strconv.ParseFloat(strings.TrimSpace(num), 64)
		if err != nil {
			return Delay{}, fmt.Errorf("%q is not a number of seconds, or site=seconds such as example.org=5", clip(part, 100))
		}
		if err := d.set(site, n); err != nil {
			return Delay{}, err
		}
	}
	return d.norm(), d.Check()
}

func (d *Delay) set(site string, n float64) error {
	if site == others {
		if d.All != 0 {
			return errors.New("the delay for every site is given twice")
		}
		if d.All = n; n == 0 {
			d.All = -1 // Check refuses it; left out it would mean the default
		}
		return nil
	}
	if _, ok := d.Sites[site]; ok {
		return fmt.Errorf("the delay for %s is given twice", clip(site, 100))
	}
	if d.Sites == nil {
		d.Sites = map[string]float64{}
	}
	d.Sites[site] = n
	return nil
}

// norm leaves out a delay for all that is the default anyway.
func (d Delay) norm() Delay {
	if d.All == minDelay {
		d.All = 0
	}
	return d
}

func (d Delay) MarshalJSON() ([]byte, error) {
	if len(d.Sites) == 0 {
		return json.Marshal(d.All)
	}
	m := maps.Clone(d.Sites)
	if d.All != 0 {
		m[others] = d.All
	}
	return json.Marshal(m)
}

func (d *Delay) UnmarshalJSON(b []byte) error {
	*d = Delay{}
	if b = bytes.TrimSpace(b); len(b) > 0 && b[0] == '{' {
		var m map[string]float64
		if err := json.Unmarshal(b, &m); err != nil {
			return errors.New("site_delay_seconds: want a number of seconds for each site")
		}
		for h, n := range m {
			if err := d.set(h, n); err != nil {
				return err
			}
		}
		return nil
	}
	if err := json.Unmarshal(b, &d.All); err != nil {
		return errors.New("site_delay_seconds: want a number of seconds, or an object of them by site")
	}
	return nil
}
