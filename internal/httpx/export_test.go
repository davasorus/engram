package httpx

import (
	"net"
	"net/http"
	"net/url"
)

func CheckRedirectForTest(from, to string) error {
	prev, _ := url.Parse(from)
	req := &http.Request{URL: mustURL(to)}
	return checkProviderRedirect(req, []*http.Request{{URL: prev}})
}

func CheckProviderAddressForTest(raw string) error {
	return checkProviderAddress(mustURL(raw))
}

func BlockedIPForTest(ip net.IP) bool { return blockedIP(ip) }

func mustURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil {
		panic(err)
	}
	return u
}
