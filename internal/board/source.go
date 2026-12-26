package board

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dnexdev/openintern/internal/model"
)

const (
	maxDumpBytes      = 128 << 20
	maxAncillaryBytes = 16 << 20
)

// One loader per published file.
type (
	dumpCache      = loader[*model.JobsDump]
	companiesCache = loader[[]model.DumpCompany]
	healthCache    = loader[*HealthSnapshot]
)

// Store owns independent, guarded caches so tests and separately configured
// servers cannot leak state into one another.
type Store struct {
	dumpSource      string
	companiesSource string
	healthSource    string
	killSource      string
	client          *http.Client
	now             func() time.Time
	dumpRefresh     time.Duration
	killRefresh     time.Duration

	canonicalCompanySlug func(string) string
	jobAlias             func(string) string
	jobAliasByPrefix     func(string) string
	jobPath              func(string, string, string) string
	applyURLAllowed      func(string, string) bool
	isDelisted           func(string) bool
	isPublic             func(model.DumpJob, time.Time) bool

	mu        sync.RWMutex
	dump      dumpCache
	companies companiesCache
	health    healthCache
	kill      killCache

	killLoad sync.Mutex

	// The public job set shared by requests (live.go). shareLive is false
	// when a caller replaced a publishing rule: its answers cannot be kept.
	liveCache atomic.Pointer[liveSet]
	liveBuild sync.Mutex
	shareLive bool
}

// NewStore creates a dump-backed store. It does not perform I/O until the
// first method call.
func NewStore(opts Options) *Store {
	dumpSource := strings.TrimSpace(opts.DumpSource)
	if dumpSource == "" {
		dumpSource = strings.TrimSpace(os.Getenv("JOBS_DUMP_URL"))
	}
	if dumpSource == "" {
		dumpSource = DefaultDumpURL
	}
	healthSource := strings.TrimSpace(opts.HealthSource)
	if healthSource == "" {
		healthSource = strings.TrimSpace(os.Getenv("HEALTH_SNAPSHOT_URL"))
	}
	if healthSource == "" {
		healthSource = siblingSource(dumpSource, "health.json")
	}
	killSource := strings.TrimSpace(opts.KillSwitchSource)
	if killSource == "" {
		killSource = strings.TrimSpace(os.Getenv("OPENINTERN_KILL_SWITCH_URL"))
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: HTTPTimeout}
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	dumpRefresh := opts.DumpRefresh
	if dumpRefresh <= 0 {
		dumpRefresh = DumpRefreshInterval
	}
	killRefresh := opts.KillRefresh
	if killRefresh <= 0 {
		killRefresh = KillSwitchRefreshInterval
	}

	s := &Store{
		dumpSource:           dumpSource,
		companiesSource:      siblingSource(dumpSource, "companies.json"),
		healthSource:         healthSource,
		killSource:           killSource,
		client:               client,
		now:                  now,
		dumpRefresh:          dumpRefresh,
		killRefresh:          killRefresh,
		canonicalCompanySlug: opts.CanonicalCompanySlug,
		jobAlias:             opts.JobAlias,
		jobAliasByPrefix:     opts.JobAliasByPrefix,
		jobPath:              opts.JobPath,
		applyURLAllowed:      opts.ApplyURLAllowed,
		isDelisted:           opts.IsDelisted,
		isPublic:             opts.IsPublic,
	}
	s.shareLive = opts.IsPublic == nil && opts.IsDelisted == nil && opts.ApplyURLAllowed == nil
	s.fillDefaults()
	return s
}

func siblingSource(source, name string) string {
	u, err := url.Parse(source)
	if err == nil && (u.Scheme == "http" || u.Scheme == "https" || u.Scheme == "file") {
		if u.Scheme == "file" {
			u.Path = filepath.ToSlash(filepath.Join(filepath.Dir(u.Path), name))
			return u.String()
		}
		u.Path = strings.TrimSuffix(u.Path, filepath.Base(u.Path)) + name
		u.RawQuery = ""
		u.Fragment = ""
		return u.String()
	}
	return filepath.Join(filepath.Dir(source), name)
}

func (s *Store) readSource(ctx context.Context, source string, limit int64) ([]byte, error) {
	if source == "" {
		return nil, errors.New("source is not configured")
	}
	u, err := url.Parse(source)
	if err == nil && (u.Scheme == "http" || u.Scheme == "https") {
		requestCtx, cancel := context.WithTimeout(ctx, HTTPTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, source, nil)
		if err != nil {
			return nil, fmt.Errorf("create GET request: %w", err)
		}
		res, err := s.client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("GET %s: %w", source, err)
		}
		defer res.Body.Close()
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
			return nil, fmt.Errorf("GET %s: HTTP %d", source, res.StatusCode)
		}
		body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", source, err)
		}
		if int64(len(body)) > limit {
			return nil, fmt.Errorf("read %s: response exceeds %d bytes", source, limit)
		}
		return body, nil
	}
	path := source
	if err == nil && u.Scheme == "file" {
		path = u.Path
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("read %s: file exceeds %d bytes", path, limit)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return body, nil
}

func (s *Store) jobsDump(ctx context.Context) (*model.JobsDump, error) {
	return s.dump.get(ctx, s.now, s.loadPolicy(retryWithoutCopy, retryWithoutCopyMax), s.loadJobs)
}

// loadPolicy is shared by the three files but for the pause between loads
// while there is no copy. Reloads that no request waits for are off unless
// OPENINTERN_RELOAD_AHEAD=on; it is read on each call.
func (s *Store) loadPolicy(retry, retryMax time.Duration) loadPolicy {
	return loadPolicy{
		refresh:  s.dumpRefresh,
		retry:    retry,
		retryMax: retryMax,
		ahead:    os.Getenv("OPENINTERN_RELOAD_AHEAD") == "on",
	}
}

func (s *Store) loadJobs(ctx context.Context) (*model.JobsDump, error) {
	body, err := s.readSource(ctx, s.dumpSource, maxDumpBytes)
	if err != nil {
		return nil, err
	}
	var dump model.JobsDump
	if err := json.Unmarshal(body, &dump); err != nil {
		return nil, fmt.Errorf("decode jobs dump: %w", err)
	}
	if dump.Jobs == nil {
		return nil, errors.New("decode jobs dump: missing jobs array")
	}
	if dump.Count == 0 && len(dump.Jobs) > 0 {
		dump.Count = len(dump.Jobs)
	}
	return &dump, nil
}

// companiesDump reports false while companies.json has never loaded. Older
// releases do not publish it, so that answer stands for a whole interval.
func (s *Store) companiesDump(ctx context.Context) ([]model.DumpCompany, bool) {
	companies, err := s.companies.get(ctx, s.now, s.loadPolicy(s.dumpRefresh, s.dumpRefresh), s.loadCompanies)
	if err != nil {
		return nil, false
	}
	return companies, true
}

func (s *Store) loadCompanies(ctx context.Context) ([]model.DumpCompany, error) {
	body, err := s.readSource(ctx, s.companiesSource, maxAncillaryBytes)
	if err != nil {
		return nil, err
	}
	var wrapper model.CompaniesDump
	if err := json.Unmarshal(body, &wrapper); err != nil {
		return nil, fmt.Errorf("decode companies dump: %w", err)
	}
	if wrapper.Companies == nil {
		return nil, errors.New("decode companies dump: missing companies array")
	}
	return wrapper.Companies, nil
}

func (s *Store) HealthSnapshot(ctx context.Context) (*HealthSnapshot, error) {
	return s.health.get(ctx, s.now, s.loadPolicy(retryWithoutCopy, retryWithoutCopyMax), s.loadHealth)
}

func (s *Store) loadHealth(ctx context.Context) (*HealthSnapshot, error) {
	body, err := s.readSource(ctx, s.healthSource, maxAncillaryBytes)
	if err != nil {
		return nil, err
	}
	var snapshot HealthSnapshot
	if err := json.Unmarshal(body, &snapshot); err != nil {
		return nil, fmt.Errorf("decode health snapshot: %w", err)
	}
	var presence struct {
		Stats json.RawMessage `json:"stats"`
	}
	if json.Unmarshal(body, &presence) != nil || len(presence.Stats) == 0 || string(presence.Stats) == "null" || snapshot.RecentIngestRuns == nil {
		return nil, errors.New("decode health snapshot: missing stats or recent_ingest_runs")
	}
	return &snapshot, nil
}
