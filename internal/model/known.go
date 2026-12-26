package model

import (
	"context"
	"sync"
)

// KnownPostings is how ingest and an adapter that reads a board through the
// board's own search agree on what the read proved.
//
// A search returns the postings that match it, not the board, so a stored
// job that is missing from the results is not known to be closed. Ingest
// hands the adapter the apply links of the company's active jobs. The
// adapter asks the board about each one its search did not return and marks
// as gone only those the board no longer lists. Ingest retires a job that
// is missing from a searched board only when it is marked gone.
//
// The same links, and the external ids, also tell an adapter which postings
// a stored job stands on (Stored). An adapter that leaves out a posting's
// detail request because of its title does so only for the others, so a
// stored job is judged on what it was judged on before.
//
// A nil *KnownPostings is valid: it knows nothing and records nothing.
type KnownPostings struct {
	urls   []string
	stored map[string]bool // "id <external id>" and "url <apply link>"

	mu       sync.Mutex
	searched bool
	gone     map[string]bool
	moved    map[string]string
}

// NewKnownPostings holds the apply links of a company's active jobs and,
// when given, their external ids.
func NewKnownPostings(applyURLs []string, externalIDs ...string) *KnownPostings {
	k := &KnownPostings{urls: append([]string(nil), applyURLs...), stored: map[string]bool{}, gone: map[string]bool{}, moved: map[string]string{}}
	for _, u := range applyURLs {
		k.stored["url "+u] = true
	}
	for _, id := range externalIDs {
		k.stored["id "+id] = true
	}
	return k
}

// Stored reports whether an active stored job is this posting: one has
// this external id or this apply link, or the board now lists one under
// this link (MarkListedAt). An empty id or link matches nothing.
func (k *KnownPostings) Stored(externalID, applyURL string) bool {
	if k == nil {
		return false
	}
	if (externalID != "" && k.stored["id "+externalID]) || (applyURL != "" && k.stored["url "+applyURL]) {
		return true
	}
	if applyURL == "" {
		return false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, now := range k.moved {
		if now == applyURL {
			return true
		}
	}
	return false
}

// ApplyURLs are the links ingest handed over.
func (k *KnownPostings) ApplyURLs() []string {
	if k == nil {
		return nil
	}
	return k.urls
}

// MarkSearched records that a board was read through its search, so the
// postings returned are not the whole board.
func (k *KnownPostings) MarkSearched() {
	if k == nil {
		return
	}
	k.mu.Lock()
	k.searched = true
	k.mu.Unlock()
}

// MarkGone records that the board was asked for this posting and does not
// list it any more.
func (k *KnownPostings) MarkGone(applyURL string) {
	if k == nil {
		return
	}
	k.mu.Lock()
	k.gone[applyURL] = true
	k.mu.Unlock()
}

// MarkListedAt records that the board still lists this posting, under
// another link: an employer's edit of the title or the location changes it.
func (k *KnownPostings) MarkListedAt(applyURL, now string) {
	if k == nil {
		return
	}
	k.mu.Lock()
	k.moved[applyURL] = now
	k.mu.Unlock()
}

// ListedAt is the link the board now lists this posting under, or "" when
// the adapter found no other.
func (k *KnownPostings) ListedAt(applyURL string) string {
	if k == nil {
		return ""
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.moved[applyURL]
}

// Searched reports whether any board was read through its search.
func (k *KnownPostings) Searched() bool {
	if k == nil {
		return false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.searched
}

// Gone reports whether the board was asked for this posting and no longer
// lists it.
func (k *KnownPostings) Gone(applyURL string) bool {
	if k == nil {
		return false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.gone[applyURL]
}

type knownPostingsKey struct{}

// WithKnownPostings hands k to the adapters called under ctx.
func WithKnownPostings(ctx context.Context, k *KnownPostings) context.Context {
	return context.WithValue(ctx, knownPostingsKey{}, k)
}

// KnownPostingsFrom is the value WithKnownPostings stored, or nil.
func KnownPostingsFrom(ctx context.Context) *KnownPostings {
	k, _ := ctx.Value(knownPostingsKey{}).(*KnownPostings)
	return k
}
