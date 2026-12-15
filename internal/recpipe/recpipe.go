// Package recpipe is the recording pipeline (recording-oss-upgrade-plan
// R2): it watches the rtpengine-recording daemon's OUTPUT directory,
// parses each finished call's metadata, classifies tracks (agent/user
// legs), uploads artifacts through a Storage backend, indexes them in
// PostgreSQL, and emits gvos.recording.completed events.
//
// Pipeline position: rtpengine-recording daemon (DUX→WAV) writes
// /output → recpipe (this package) → Storage + PG + NATS → the play
// API serves presigned/stream URLs from the recordings table.
package recpipe

import (
	"fmt"
	"regexp"
	"strings"
)

// Track classification of one recording file.
type Track string

const (
	TrackAgent Track = "agent"
	TrackUser  Track = "user"
)

// Recording is one finished artifact the uploader works on.
type Recording struct {
	CallID    string
	Track     Track
	LocalPath string // absolute path in the output dir
	SizeBytes int64
}

// outputFilenames look like <call-id>-<ssrc|mix>.wav (the daemon's
// --output-pattern=%c-%t, --output-format=wav). The call-id may
// contain %-escapes (%40 = '@') — they are normalized back.
// MP3 is not accepted: the early-stage pipeline is WAV only.
var outputNameRe = regexp.MustCompile(`^(?P<call>.+)-(?P<tag>[0-9a-f]{8,}|mix)\.wav$`)

// ParseOutputName splits a daemon output filename into its call-id and
// track hint. The SSRC→leg classification (agent/user) is NOT
// decidable from the name alone — the caller uses the DUX metadata
// (A-leg from-tag / c= IP) per recording-oss-upgrade-plan §1.3; this
// returns TrackAgent for the first-seen SSRC and TrackUser otherwise
// via the caller-provided classifier.
func ParseOutputName(name string) (callID string, ok bool) {
	m := outputNameRe.FindStringSubmatch(name)
	if m == nil {
		return "", false
	}
	call := m[1]
	// Un-escape rtpengine's filename encoding (%40 -> '@' etc).
	if strings.Contains(call, "%") {
		call = unescape(call)
	}
	return call, true
}

// unescape decodes %XX hex escapes (rtpengine normalizes special
// characters in filenames to %XX).
func unescape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			hi, ok1 := hexVal(s[i+1])
			lo, ok2 := hexVal(s[i+2])
			if ok1 && ok2 {
				b.WriteByte(hi<<4 | lo)
				i += 2
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func hexVal(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

// ObjectKey is the storage key layout: recordings/<yyyy-mm>/<call>/<track>.<fmt>
func ObjectKey(callID string, track Track, format string, at string) string {
	month := at
	if len(month) >= 7 {
		month = month[:7]
	}
	return fmt.Sprintf("recordings/%s/%s/%s.%s", month, callID, track, format)
}
