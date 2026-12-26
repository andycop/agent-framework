package main

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/andycop/agent-framework/fork"
)

// Endpoints af knows from its environment, and which key goes to which.
//
// AF_BASE_URL with AF_API_KEY is the default endpoint, as always. af serve
// starts af fork with each other endpoint the fork uses as three variables,
// n counting from 1 without gaps:
//
//	AF_ENDPOINT_<n>_NAME  the endpoint's name in the viewer's settings
//	AF_ENDPOINT_<n>_URL   its base URL
//	AF_ENDPOINT_<n>_KEY   its key (absent when it needs none)
//
// Keys travel only in the environment, never on the command line, which
// names endpoints by name (af fork --pairs). A key is sent only to the
// endpoint it belongs to (keyFor).

// defaultEndpointName names AF_BASE_URL's endpoint, as the viewer does.
const defaultEndpointName = "default"

// maxEnvEndpoints bounds the AF_ENDPOINT_<n>_ variables read.
const maxEnvEndpoints = 64

// envEndpoint is one endpoint from the environment.
type envEndpoint struct {
	Name, URL, Key string
	Default        bool
}

// endpointsFromEnv reads the default endpoint and the AF_ENDPOINT_<n>_
// variables, stopping at the first n without a URL.
func endpointsFromEnv(getenv func(string) string) []envEndpoint {
	var out []envEndpoint
	if u := getenv("AF_BASE_URL"); u != "" {
		out = append(out, envEndpoint{Name: defaultEndpointName, URL: u, Key: getenv("AF_API_KEY"), Default: true})
	}
	for n := 1; n <= maxEnvEndpoints; n++ {
		v := func(field string) string { return getenv("AF_ENDPOINT_" + strconv.Itoa(n) + "_" + field) }
		u := v("URL")
		if u == "" {
			break
		}
		out = append(out, envEndpoint{Name: v("NAME"), URL: u, Key: v("KEY")})
	}
	return out
}

// sameBaseURL compares base URLs ignoring a trailing slash and the case of
// the scheme and host.
func sameBaseURL(a, b string) bool {
	norm := func(raw string) string {
		u, err := url.Parse(strings.TrimRight(strings.TrimSpace(raw), "/"))
		if err != nil || u.Host == "" {
			return strings.TrimRight(strings.TrimSpace(raw), "/")
		}
		u.Scheme, u.Host = strings.ToLower(u.Scheme), strings.ToLower(u.Host)
		return u.String()
	}
	return norm(a) == norm(b)
}

// keyFor returns the key to send to baseURL ("" for none): the key of the
// endpoint with exactly this base URL, the default included. Sharing only a
// scheme, host and port is not enough: af's older rule sent AF_API_KEY to
// any path on the default's host, which let a listed base URL on that host
// receive the default key. When several endpoints have this exact address
// with different keys, none is sent rather than guess.
func keyFor(eps []envEndpoint, baseURL string) string {
	found, key := false, ""
	for _, e := range eps {
		if !sameBaseURL(e.URL, baseURL) {
			continue
		}
		if found && e.Key != key {
			return ""
		}
		found, key = true, e.Key
	}
	return key
}

// endpointKeys lists every key in the environment, to keep out of anything
// af records or prints.
func endpointKeys(eps []envEndpoint) []string {
	var out []string
	for _, e := range eps {
		if e.Key != "" {
			out = append(out, e.Key)
		}
	}
	return out
}

// parsePairs reads af fork --pairs: a comma list of endpoint=model, where
// the endpoint is a name from the environment (default for AF_BASE_URL)
// or a base URL. The first "=" ends the endpoint; a model name may hold one.
func parsePairs(list string, eps []envEndpoint) ([]fork.EndpointModel, error) {
	var out []fork.EndpointModel
	for _, item := range splitList(list) {
		name, model, ok := strings.Cut(item, "=")
		name, model = strings.TrimSpace(name), strings.TrimSpace(model)
		if !ok || name == "" || model == "" {
			return nil, fmt.Errorf("pair %q: want endpoint=model", item)
		}
		if strings.Contains(name, "://") {
			out = append(out, fork.EndpointModel{BaseURL: name, Model: model})
			continue
		}
		u := ""
		for _, e := range eps {
			if e.Name == name {
				u = e.URL
				break
			}
		}
		if u == "" {
			if name == defaultEndpointName {
				return nil, errors.New("pair names the default endpoint, but AF_BASE_URL is not set")
			}
			var names []string
			for _, e := range eps {
				names = append(names, e.Name)
			}
			have := "none"
			if len(names) > 0 {
				have = strings.Join(names, ", ")
			}
			return nil, fmt.Errorf("pair %q: no endpoint named %s in the environment (have: %s); give a base URL instead, or start the fork from the viewer", item, name, have)
		}
		out = append(out, fork.EndpointModel{BaseURL: u, Model: model})
	}
	return out, nil
}
