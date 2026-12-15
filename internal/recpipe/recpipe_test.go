package recpipe

import (
	"testing"
)

func TestParseOutputName(t *testing.T) {
	cases := []struct {
		in   string
		call string
		ok   bool
	}{
		{"1-1%40172.22.0.9-eadce8fa0994b150.wav", "1-1@172.22.0.9", true},
		{"manual-poc-9-e49ddab98320ab75.wav", "manual-poc-9", true},
		{"callid-mix.wav", "callid", true},
		{"callid-mix.mp3", "", false},
		{"nope.txt", "", false},
		{"noextension", "", false},
	}
	for _, c := range cases {
		call, ok := ParseOutputName(c.in)
		if ok != c.ok || (ok && call != c.call) {
			t.Errorf("ParseOutputName(%q) = %q %v, want %q %v", c.in, call, ok, c.call, c.ok)
		}
	}
}

func TestObjectKey(t *testing.T) {
	k := ObjectKey("call-1", TrackAgent, "wav", "2026-11-20T15:00:00Z")
	if k != "recordings/2026-11/call-1/agent.wav" {
		t.Errorf("key = %q", k)
	}
}
