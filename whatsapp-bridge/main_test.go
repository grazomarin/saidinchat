package main

import (
	"testing"
	"time"
)

// bareUser must strip everything from '@' onward so the history-sync sender
// column matches the live path's bare user (msg.Info.Sender.User).
func TestBareUser(t *testing.T) {
	cases := []struct{ in, want string }{
		{"14155550001@s.whatsapp.net", "14155550001"},
		{"15550001000042@lid", "15550001000042"},
		{"12345@g.us", "12345"},
		{"14155550001", "14155550001"}, // already bare
		{"", ""},
		{"@only", ""},
	}
	for _, c := range cases {
		if got := bareUser(c.in); got != c.want {
			t.Errorf("bareUser(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestSanitizeFilenameComponent(t *testing.T) {
	cases := []struct{ in, want string }{
		{"ABC123", "ABC123"},
		{"a-b_c", "a-b_c"},
		{"a/b", "a_b"},
		{"a:b", "a_b"},
		{"a.b", "a_b"},
		{"3EB0F/../x", "3EB0F____x"},
		{"", ""},
	}
	for _, c := range cases {
		if got := sanitizeFilenameComponent(c.in); got != c.want {
			t.Errorf("sanitizeFilenameComponent(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestUniqueMediaFilename(t *testing.T) {
	cases := []struct{ id, filename, want string }{
		{"3EB0ABC", "image_20260704_120000.jpg", "3EB0ABC_image_20260704_120000.jpg"},
		{"A/B", "video_x.mp4", "A_B_video_x.mp4"},
		{"", "image_x.jpg", "image_x.jpg"}, // no id -> unchanged
		{"ID", "", ""},                     // no filename -> unchanged
	}
	for _, c := range cases {
		if got := uniqueMediaFilename(c.id, c.filename); got != c.want {
			t.Errorf("uniqueMediaFilename(%q, %q) = %q, want %q", c.id, c.filename, got, c.want)
		}
	}

	// Core property (H3): two distinct message IDs sharing the same base
	// filename (the same-second collision case) must yield distinct filenames.
	base := "image_20260704_120000.jpg"
	if a, b := uniqueMediaFilename("MSGA", base), uniqueMediaFilename("MSGB", base); a == b {
		t.Errorf("expected distinct filenames for distinct ids, both = %q", a)
	}
}

// latestValidTimestamp underpins H2b: the chat's last_message_time is the max
// valid timestamp across the whole conversation, ignoring zero values, and does
// not depend on the position of the newest element.
func TestLatestValidTimestamp(t *testing.T) {
	var zero time.Time
	t1 := time.Unix(1_600_000_000, 0)
	t2 := time.Unix(1_700_000_000, 0)
	t3 := time.Unix(1_650_000_000, 0)

	cases := []struct {
		name string
		in   []time.Time
		want time.Time
	}{
		{"empty", nil, zero},
		{"all zero", []time.Time{zero, zero}, zero},
		{"single", []time.Time{t1}, t1},
		{"max not first", []time.Time{t1, t2, t3}, t2},
		{"zeros ignored", []time.Time{zero, t3, zero, t1}, t3},
	}
	for _, c := range cases {
		if got := latestValidTimestamp(c.in); !got.Equal(c.want) {
			t.Errorf("%s: latestValidTimestamp(%v) = %v, want %v", c.name, c.in, got, c.want)
		}
	}
}
