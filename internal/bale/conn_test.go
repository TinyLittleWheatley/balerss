package bale

import "testing"

func TestNormalizeToken(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"eyJhbGciOiJSUzI1NiJ9.abc.def", "eyJhbGciOiJSUzI1NiJ9.abc.def"},
		{"access_token=eyJhbGciOiJSUzI1NiJ9.abc.def", "eyJhbGciOiJSUzI1NiJ9.abc.def"},
		{"foo=bar; access_token=tok123; baz=qux", "tok123"},
		{"  access_token=tok123  ", "tok123"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := NormalizeToken(tc.in); got != tc.want {
			t.Errorf("NormalizeToken(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestSplitFullMethod(t *testing.T) {
	svc, method, err := splitFullMethod("/bale.messaging.v2.Messaging/LoadHistory")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if svc != "bale.messaging.v2.Messaging" || method != "LoadHistory" {
		t.Fatalf("got (%q, %q)", svc, method)
	}
	if _, _, err := splitFullMethod("invalid"); err == nil {
		t.Fatalf("expected error for invalid method")
	}
}
