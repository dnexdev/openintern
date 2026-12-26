package model

import "testing"

func TestKnownPostingsStored(t *testing.T) {
	var none *KnownPostings
	if none.Stored("a", "https://example.com/a") {
		t.Error("a nil KnownPostings knows a stored posting")
	}
	k := NewKnownPostings([]string{"https://example.com/a", ""}, "id-b", "")
	for _, tc := range []struct {
		id, link string
		want     bool
	}{
		{"", "https://example.com/a", true},
		{"id-b", "", true},
		{"id-b", "https://example.com/other", true},
		{"other", "https://example.com/a", true},
		{"other", "https://example.com/other", false},
		// A link is not an id, and an id is not a link.
		{"https://example.com/a", "id-b", false},
		// A stored job with an empty id or link does not make every posting
		// without one a stored posting.
		{"", "", false},
		{"", "https://example.com/c", false},
	} {
		if got := k.Stored(tc.id, tc.link); got != tc.want {
			t.Errorf("Stored(%q, %q) = %v, want %v", tc.id, tc.link, got, tc.want)
		}
	}
	// The board lists a stored posting under another link now.
	k.MarkListedAt("https://example.com/a", "https://example.com/c")
	if !k.Stored("", "https://example.com/c") || !k.Stored("", "https://example.com/a") || k.Stored("", "https://example.com/d") {
		t.Error("after MarkListedAt: want the old and the new link stored, and no other")
	}
}
