package board

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/dnexdev/openintern/internal/model"
)

type KillSwitch struct {
	Jobs        map[string]struct{}
	Companies   map[string]struct{}
	Hosts       map[string]struct{}
	Maintenance bool
	Message     *string
}

// killCache is the list in force and how the last attempts to read it went.
type killCache struct {
	value     KillSwitch
	loaded    bool      // value was read from the source at least once
	checkedAt time.Time // the last successful read
	failedAt  time.Time // the last failed read since then; zero after a success
}

// KillSwitchRetryInterval is how long a failed read is remembered before the
// source is asked again. It is short because the two states it ends are bad:
// an out-of-date list, or no list and a site that answers 503.
const KillSwitchRetryInterval = 30 * time.Second

// ErrKillSwitchUnavailable is returned while a kill switch source is
// configured and no list has been read from it. The store shows no listing
// then: one of them may be on the list nobody could read.
var ErrKillSwitchUnavailable = errors.New("kill switch: no list has been loaded")

const killSwitchKeys = "jobs, companies, hosts, maintenance, message"

func emptyKillSwitch() KillSwitch {
	return KillSwitch{
		Jobs:      make(map[string]struct{}),
		Companies: make(map[string]struct{}),
		Hosts:     make(map[string]struct{}),
	}
}

func parseStringSet(raw json.RawMessage, field string) (map[string]struct{}, error) {
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, errors.New("kill switch: invalid JSON")
	}
	values, ok := decoded.([]any)
	if !ok {
		return nil, fmt.Errorf("kill switch: %s must be a list of strings", field)
	}
	out := make(map[string]struct{})
	for _, item := range values {
		value, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("kill switch: %s must be a list of strings", field)
		}
		value = strings.ToLower(strings.TrimSpace(value))
		if value != "" {
			out[value] = struct{}{}
		}
	}
	return out, nil
}

// ParseKillSwitch reads a kill switch file. The file must be one JSON object
// whose keys are among jobs, companies, hosts (lists of strings), maintenance
// (true or false) and message (a string); {} hides nothing. Anything else is
// an error, because a file that is read as "nothing to hide" lifts every
// removal: a list in place of the object, a misspelt or repeated key, null or
// another type for a value, text after the object. Errors never quote the
// file.
func ParseKillSwitch(data []byte) (KillSwitch, error) {
	invalid := func(dec *json.Decoder) (KillSwitch, error) {
		return KillSwitch{}, fmt.Errorf("kill switch: invalid JSON near byte %d", dec.InputOffset())
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	open, err := dec.Token()
	if err != nil {
		return invalid(dec)
	}
	if open != json.Delim('{') {
		return KillSwitch{}, errors.New("kill switch: the file must be a JSON object")
	}
	ks := emptyKillSwitch()
	seen := make(map[string]bool)
	for n := 1; dec.More(); n++ {
		token, err := dec.Token()
		if err != nil {
			return invalid(dec)
		}
		key, _ := token.(string)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return invalid(dec)
		}
		if seen[key] {
			return KillSwitch{}, fmt.Errorf("kill switch: key number %d repeats an earlier key", n)
		}
		seen[key] = true
		switch key {
		case "jobs":
			ks.Jobs, err = parseStringSet(raw, key)
		case "companies":
			ks.Companies, err = parseStringSet(raw, key)
		case "hosts":
			ks.Hosts, err = parseStringSet(raw, key)
		case "maintenance":
			var decoded any
			_ = json.Unmarshal(raw, &decoded)
			on, ok := decoded.(bool)
			if !ok {
				err = errors.New("kill switch: maintenance must be true or false")
			}
			ks.Maintenance = on
		case "message":
			var decoded any
			_ = json.Unmarshal(raw, &decoded)
			text, ok := decoded.(string)
			if !ok {
				err = errors.New("kill switch: message must be a string")
			}
			if text = strings.TrimSpace(text); text != "" {
				text = truncateUTF16(text, 500)
				ks.Message = &text
			}
		default:
			err = fmt.Errorf("kill switch: key number %d is not one of %s", n, killSwitchKeys)
		}
		if err != nil {
			return KillSwitch{}, err
		}
	}
	if _, err := dec.Token(); err != nil {
		return invalid(dec)
	}
	if _, err := dec.Token(); err != io.EOF {
		return KillSwitch{}, errors.New("kill switch: text after the JSON object")
	}
	return ks, nil
}

// killInForce answers without reading the source when it can: from a list
// that is still fresh, or from a failed read too recent to repeat.
func (s *Store) killInForce(now time.Time) (value KillSwitch, err error, ok bool) {
	s.mu.RLock()
	cached := s.kill
	s.mu.RUnlock()
	if cached.loaded && now.Sub(cached.checkedAt) < s.killRefresh {
		return cached.value, nil, true
	}
	if !cached.failedAt.IsZero() && now.Sub(cached.failedAt) < KillSwitchRetryInterval {
		if cached.loaded {
			return cached.value, nil, true
		}
		return KillSwitch{}, ErrKillSwitchUnavailable, true
	}
	return KillSwitch{}, nil, false
}

// killFailure says why a read failed without naming the source (address,
// host or path: it may carry a token) or quoting the file, which names what
// is hidden.
func killFailure(err error, source string) string {
	var urlErr *url.Error
	var pathErr *fs.PathError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "the source did not answer in time"
	case errors.As(err, &urlErr):
		// The text of a network error names the host, so only its kind is given.
		var dnsErr *net.DNSError
		var opErr *net.OpError
		switch {
		case errors.As(urlErr.Err, &dnsErr):
			return "request failed: the host name was not found"
		case errors.As(urlErr.Err, &opErr):
			return "request failed: could not connect"
		}
		return "request failed"
	case errors.As(err, &pathErr):
		return "read failed: " + pathErr.Err.Error()
	}
	return strings.ReplaceAll(strings.TrimPrefix(err.Error(), "kill switch: "), source, "the source")
}

// RefreshKillSwitch returns the list in force, reading the source again when
// the copy in memory is older than the refresh window.
//
// With no source configured there is nothing to hide and nothing to read:
// the answer is an empty list and never an error.
//
// With a source, a read that fails (unreachable, slow, or a file
// ParseKillSwitch refuses) changes nothing: the last good list stays in
// force and the source is asked again after KillSwitchRetryInterval. While no
// list has ever been read the answer is ErrKillSwitchUnavailable. One read
// runs at a time, the callers that arrive meanwhile wait for it and share its
// result, and it does not stop when the request that started it is
// cancelled, so one visitor going away cannot fail it for the others.
func (s *Store) RefreshKillSwitch(ctx context.Context) (KillSwitch, error) {
	if s.killSource == "" {
		s.mu.RLock()
		value := s.kill.value
		s.mu.RUnlock()
		if value.Jobs == nil {
			return emptyKillSwitch(), nil
		}
		return value, nil
	}
	if value, err, ok := s.killInForce(s.now()); ok {
		return value, err
	}

	s.killLoad.Lock()
	defer s.killLoad.Unlock()
	now := s.now()
	if value, err, ok := s.killInForce(now); ok {
		return value, err
	}

	requestCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), KillSwitchHTTPTimeout)
	defer cancel()
	body, err := s.readSource(requestCtx, s.killSource, maxAncillaryBytes)
	var value KillSwitch
	if err == nil {
		value, err = ParseKillSwitch(body)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		if !s.kill.failedAt.IsZero() {
			log.Print("kill switch: read again after a failure")
		}
		s.kill = killCache{value: value, loaded: true, checkedAt: now}
		return value, nil
	}
	s.kill.failedAt = now
	if s.kill.loaded {
		log.Printf("kill switch: not refreshed, the last good list stays in force: %s", killFailure(err, s.killSource))
		return s.kill.value, nil
	}
	log.Printf("kill switch: no list loaded, listings are withheld: %s", killFailure(err, s.killSource))
	return KillSwitch{}, ErrKillSwitchUnavailable
}

func killed(companySlug, jobID, applyURL string, ks KillSwitch) bool {
	if _, ok := ks.Jobs[strings.ToLower(jobID)]; ok {
		return true
	}
	if _, ok := ks.Companies[strings.ToLower(companySlug)]; ok {
		return true
	}
	if len(ks.Hosts) == 0 {
		return false
	}
	u, err := url.Parse(applyURL)
	if err != nil || u.Hostname() == "" {
		return true
	}
	_, ok := ks.Hosts[strings.ToLower(u.Hostname())]
	return ok
}

func (s *Store) publishable(job model.DumpJob, ks KillSwitch) bool {
	if s.isDelisted(job.ID) || killed(job.Company.Slug, job.ID, job.ApplyURL, ks) {
		return false
	}
	return s.applyURLAllowed(job.Company.Slug, job.ApplyURL)
}
