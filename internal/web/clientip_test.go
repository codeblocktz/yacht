package web

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestAClientCannotChooseItsAddress(t *testing.T) {
	const proxy = "10.42.0.7:51000"
	for name, tc := range map[string]struct {
		headers [][2]string
		want    string
	}{
		"a proxy's own word":           {[][2]string{{"X-Forwarded-For", "203.0.113.9"}}, "203.0.113.9"},
		"sent True-Client-IP":          {[][2]string{{"True-Client-IP", "198.51.100.1"}, {"X-Forwarded-For", "203.0.113.9"}}, "203.0.113.9"},
		"sent X-Real-IP":               {[][2]string{{"X-Real-IP", "198.51.100.1"}, {"X-Forwarded-For", "203.0.113.9"}}, "203.0.113.9"},
		"sent X-Forwarded-For":         {[][2]string{{"X-Forwarded-For", "198.51.100.1, 203.0.113.9"}}, "203.0.113.9"},
		"sent it as a line of its own": {[][2]string{{"X-Forwarded-For", "198.51.100.1"}, {"X-Forwarded-For", "203.0.113.9"}}, "203.0.113.9"},
		"a proxy that sets X-Real-IP":  {[][2]string{{"X-Real-IP", "203.0.113.9"}}, "203.0.113.9"},
		"one spelling of an address":   {[][2]string{{"X-Forwarded-For", "::ffff:203.0.113.9"}}, "203.0.113.9"},
		"not an address":               {[][2]string{{"X-Forwarded-For", "203.0.113.9, nonsense"}}, "10.42.0.7"},
		"no proxy":                     {nil, "10.42.0.7"},
		"True-Client-IP alone":         {[][2]string{{"True-Client-IP", "198.51.100.1"}}, "10.42.0.7"},
	} {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/", nil)
			r.RemoteAddr = proxy
			for _, h := range tc.headers {
				r.Header.Add(h[0], h[1])
			}
			if got := clientIP(r); got != tc.want {
				t.Errorf("clientIP = %s, want %s", got, tc.want)
			}
		})
	}
}

// Through the whole router: a sign-in form's limit holds whoever the caller
// says it is.
func TestRotatingTrueClientIPDoesNotDodgeTheSignInLimit(t *testing.T) {
	h := signInServer(t, &fakeAccounts{}, &fakeMailer{})
	codes := make([]int, signInAttemptsPerIP+1)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Go(func() {
			body := url.Values{"email": {fmt.Sprintf("known-rotate-%d@example.test", i)}}.Encode()
			r := httptest.NewRequest(http.MethodPost, "/sign-in", strings.NewReader(body))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("X-Forwarded-For", "203.0.113.9")
			r.Header.Set("True-Client-IP", fmt.Sprintf("198.51.100.%d", i+1))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			codes[i] = rec.Code
		})
	}
	wg.Wait()
	if !slices.Contains(codes, http.StatusTooManyRequests) {
		t.Errorf("a new True-Client-IP each time was never limited: %v", codes)
	}
}
