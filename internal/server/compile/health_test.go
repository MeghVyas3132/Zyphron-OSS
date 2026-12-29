package compile

import (
	"errors"
	"testing"
)

// A health path that no request can be made for is refused when it is set.
func TestCheckHealthPath(t *testing.T) {
	for _, ok := range []string{"", "/", "/healthz", "/api/health?deep=1", "/a%20b"} {
		if err := CheckService("shop", Service{Name: "web", Port: 80, HealthPath: ok}); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"healthz", "/%zz", "/h%", "http://x/y", "//x/y", "/a b", "/a\nb", "/a#b", "*"} {
		if err := CheckService("shop", Service{Name: "web", Port: 80, HealthPath: bad}); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q: %v", bad, err)
		}
	}
}
