package ipfilter

import "testing"

func TestParseAndContains(t *testing.T) {
	s, err := Parse(" 203.0.113.5, 198.51.100.0/24 ,,2001:db8::/32, ::ffff:192.0.2.9")
	if err != nil {
		t.Fatal(err)
	}
	if s.Len() != 4 {
		t.Fatalf("len=%d", s.Len())
	}
	for ip, want := range map[string]bool{
		"203.0.113.5": true, "203.0.113.6": false,
		"198.51.100.200": true, "198.51.101.1": false,
		"2001:db8::1": true, "2001:db9::1": false,
		"192.0.2.9": true, "bogus": false, "": false,
	} {
		if got := s.Contains(ip); got != want {
			t.Errorf("Contains(%q)=%v want %v", ip, got, want)
		}
	}
}

func TestParseEmptyAndInvalid(t *testing.T) {
	s, err := Parse("")
	if err != nil || s.Len() != 0 || s.Contains("1.2.3.4") {
		t.Fatalf("empty set misbehaves: %v", err)
	}
	for _, bad := range []string{"not-an-ip", "10.0.0.0/33", "1.2.3.4,xyz"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
	var nilSet *Set
	if nilSet.Contains("1.2.3.4") || nilSet.Len() != 0 {
		t.Fatal("nil set must be empty")
	}
}
