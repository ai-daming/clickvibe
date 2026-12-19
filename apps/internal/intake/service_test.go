package intake

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDiscussionRequiresDedicatedBearer(t *testing.T) {
	for _, tc := range []struct {
		secret, auth string
		want         int
	}{
		{"", "Bearer ", 401}, {"private", "", 401}, {"private", "Basic YTpi", 401}, {"private", "Bearer runner", 401}, {"private", "Bearer private", 400},
	} {
		r := httptest.NewRequest("POST", "/v1/discuss", strings.NewReader(`{}`))
		r.Header.Set("Authorization", tc.auth)
		w := httptest.NewRecorder()
		Handler(Config{}, tc.secret).ServeHTTP(w, r)
		if w.Code != tc.want || w.Body.Len() != 0 {
			t.Fatalf("got %d %q", w.Code, w.Body.String())
		}
	}
}
