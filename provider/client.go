package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const (
	defaultBaseURL  = "https://api4.thetvdb.com/v4"
	defaultAPIKey   = "9bad61f9-16d5-468d-9c98-4c4038c13706"
	maxRetries      = 3
	maxResponseBody = 2 << 20 // 2 MB

	// episodesCacheTTL bounds how long a fetched bulk episode list is reused.
	// The server fetches one season at a time but the bulk endpoint returns the
	// whole series, so a short TTL lets every season of one series' refresh pass
	// share a single fetch while keeping the data fresh.
	episodesCacheTTL = 5 * time.Minute
	// seriesExtendedCacheTTL bounds how long an extended series record is reused.
	// The server requests one season gallery at a time, but every gallery needs
	// the same season index, so a short TTL lets one series refresh share a single
	// extended-series fetch while keeping the data fresh.
	seriesExtendedCacheTTL = 5 * time.Minute
	// movieExtendedCacheTTL bounds how long an extended movie record is reused
	// across Search, GetMetadata, and GetImages during one scan pass.
	movieExtendedCacheTTL = 5 * time.Minute
	// translationCacheTTL bounds how long a translation, or TVDB's answer that
	// it has none, is reused. Search and GetMetadata ask for the same title, and
	// every season or episode the server refreshes asks for all season names.
	translationCacheTTL = 5 * time.Minute
	// maxEpisodePages caps pagination of the bulk episodes endpoint (500/page)
	// so a malformed paging response cannot spin forever.
	maxEpisodePages = 100
	// Cache caps bound memory use during long scans and refresh runs. The byte
	// caps count the size of TVDB's answers; decoded, they take less. Silo comes
	// back to a series for every season and refreshes several at once, so the
	// caps leave room for a group of long shows in two languages: a daily show
	// with 15,000 episodes takes about 10 MB for each. What is pushed out too
	// early, or is larger than its cap, is fetched again for the next season.
	episodesCacheMaxEntries       = 512
	episodesCacheMaxBytes         = 64 << 20
	seriesExtendedCacheMaxEntries = 512
	seriesExtendedCacheMaxBytes   = 32 << 20
	movieExtendedCacheMaxEntries  = 2048
	movieExtendedCacheMaxBytes    = 32 << 20 // Capacity of retained movie JSON buffers.
	translationCacheMaxEntries    = 4096     // More than the rate limit allows in one TTL.
	translationCacheMaxBytes      = 4 << 20  // Retained text.
	httpMaxIdleConns              = 128
	httpMaxIdlePerHost            = 64
)

// proxyPathPrefix is where the Silo metadata proxy mounts the TVDB v4 surface.
const proxyPathPrefix = "/v1/tvdb/4"

const (
	// proxyRetryJitter caps the random delay added after a proxy's Retry-After
	// so that clients told to wait the same time do not all retry at once.
	proxyRetryJitter = 250 * time.Millisecond
	// maxProxyRetryAfter caps a single Retry-After wait so that a malformed or
	// absurd header cannot park a request indefinitely.
	maxProxyRetryAfter = time.Hour
	// defaultProxyBackpressureBudget caps the total time one request spends
	// waiting on proxy backpressure, including when the caller set no deadline.
	defaultProxyBackpressureBudget = 10 * time.Minute
)

// Client is an HTTP client for the TVDB v4 API.
type Client struct {
	httpClient  *http.Client
	apiKey      string
	baseURL     string
	proxyMode   bool         // when true, baseURL is a Silo metadata proxy
	transportMu sync.RWMutex // protects baseURL and proxyMode
	token       string       // Bearer token from /login
	tokenMu     sync.RWMutex // protects token read/write
	refreshMu   sync.Mutex   // serialises re-auth attempts
	limiter     *rate.Limiter
	rateGate    chan struct{} // serializes provisional reservations, never the wait
	// proxyBackpressureBudget is the most one request waits on proxy
	// Retry-After responses in total.
	proxyBackpressureBudget time.Duration

	episodesCache       *responseCache[string, *seriesEpisodes]
	seriesExtendedCache *responseCache[int, *SeriesExtendedRecord]
	movieExtendedCache  *responseCache[int, []byte]
	translationCache    *responseCache[string, *TranslationRecord] // nil: TVDB has none
}

// seriesEpisodes is the assembled (all-pages) result of the bulk episodes
// endpoint: the series record plus every episode for one season-type/language.
type seriesEpisodes struct {
	series   SeriesBaseRecord
	episodes []EpisodeBaseRecord
	size     int // bytes of TVDB's answers
}

func newHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = httpMaxIdleConns
	transport.MaxIdleConnsPerHost = httpMaxIdlePerHost
	return &http.Client{
		Timeout:   30 * time.Second,
		Transport: transport,
	}
}

// NewClient creates a TVDB API client with the given rate limit (requests per
// second). It uses the built-in project API key.
func NewClient(rateLimit int) *Client {
	if rateLimit <= 0 {
		rateLimit = 50
	}
	episodes := newResponseCache[string, *seriesEpisodes](episodesCacheTTL, episodesCacheMaxEntries)
	episodes.maxBytes = episodesCacheMaxBytes
	episodes.sizeOf = func(list *seriesEpisodes) int { return list.size }
	series := newResponseCache[int, *SeriesExtendedRecord](seriesExtendedCacheTTL, seriesExtendedCacheMaxEntries)
	series.maxBytes = seriesExtendedCacheMaxBytes
	series.sizeOf = func(record *SeriesExtendedRecord) int { return record.size }
	movies := newResponseCache[int, []byte](movieExtendedCacheTTL, movieExtendedCacheMaxEntries)
	movies.maxBytes = movieExtendedCacheMaxBytes
	movies.sizeOf = func(data []byte) int { return cap(data) }
	translations := newResponseCache[string, *TranslationRecord](translationCacheTTL, translationCacheMaxEntries)
	translations.maxBytes = translationCacheMaxBytes
	translations.sizeOf = func(translation *TranslationRecord) int {
		if translation == nil {
			return 0
		}
		return len(translation.Name) + len(translation.Overview) + len(translation.Tagline) + len(translation.Language)
	}
	return &Client{
		httpClient:              newHTTPClient(),
		apiKey:                  defaultAPIKey,
		baseURL:                 defaultBaseURL,
		limiter:                 rate.NewLimiter(rate.Limit(rateLimit), rateLimit),
		rateGate:                make(chan struct{}, 1),
		proxyBackpressureBudget: defaultProxyBackpressureBudget,
		episodesCache:           episodes,
		seriesExtendedCache:     series,
		movieExtendedCache:      movies,
		translationCache:        translations,
	}
}

// SetBaseURL overrides the API base URL. Used for testing.
func (c *Client) SetBaseURL(url string) {
	c.setTransport(url, false)
}

// SetProxyURL routes every request through a Silo metadata proxy at the given
// base URL (for example https://metadata.siloserver.org). The proxy answers
// /login itself and serves TVDB's own JSON, so the login flow and response
// handling are unchanged. An empty URL restores direct TVDB access. Safe to
// call while requests are in flight.
func (c *Client) SetProxyURL(proxyURL string) error {
	proxyURL = strings.TrimRight(strings.TrimSpace(proxyURL), "/")
	if proxyURL == "" {
		c.setTransport(defaultBaseURL, false)
		return nil
	}
	parsed, err := url.Parse(proxyURL)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return fmt.Errorf("tvdb: invalid metadata proxy URL %q", proxyURL)
	}
	c.setTransport(proxyURL+proxyPathPrefix, true)
	return nil
}

// ProxyMode reports whether requests are routed through a Silo metadata proxy.
func (c *Client) ProxyMode() bool {
	c.transportMu.RLock()
	defer c.transportMu.RUnlock()
	return c.proxyMode
}

// transport returns the current base URL and whether it is a metadata proxy.
func (c *Client) transport() (string, bool) {
	c.transportMu.RLock()
	defer c.transportMu.RUnlock()
	return c.baseURL, c.proxyMode
}

// setTransport switches the upstream the client talks to. When the upstream
// changes, the bearer token and the in-memory memo caches are dropped so that
// nothing issued by, or fetched from, the previous upstream is reused. A
// request already in flight may still store its result afterwards; that is
// harmless because both upstreams serve the same TVDB data, and a stale token
// is replaced by the normal 401 refresh.
func (c *Client) setTransport(baseURL string, proxyMode bool) {
	c.transportMu.Lock()
	defer c.transportMu.Unlock()
	if c.baseURL == baseURL && c.proxyMode == proxyMode {
		return
	}
	c.baseURL = baseURL
	c.proxyMode = proxyMode

	c.tokenMu.Lock()
	c.token = ""
	c.tokenMu.Unlock()

	c.episodesCache.clear()
	c.seriesExtendedCache.clear()
	c.movieExtendedCache.clear()
	c.translationCache.clear()
}

// ---------------------------------------------------------------------------
// Authentication
// ---------------------------------------------------------------------------

// authenticate posts to /login with the API key and stores the bearer token.
func (c *Client) authenticate(ctx context.Context) error {
	body, err := json.Marshal(map[string]string{"apikey": c.apiKey})
	if err != nil {
		return fmt.Errorf("tvdb: marshal login body: %w", err)
	}
	baseURL, _ := c.transport()
	reqURL := baseURL + "/login"

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("tvdb: create login request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("tvdb: login request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
		return fmt.Errorf("tvdb: login failed HTTP %d: %s", resp.StatusCode, string(respBody))
	}

	var loginResp loginResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBody)).Decode(&loginResp); err != nil {
		return fmt.Errorf("tvdb: decode login response: %w", err)
	}
	if loginResp.Data.Token == "" {
		return fmt.Errorf("tvdb: login returned empty token")
	}

	c.tokenMu.Lock()
	c.token = loginResp.Data.Token
	c.tokenMu.Unlock()

	return nil
}

// ensureToken calls authenticate if no token is set.
func (c *Client) ensureToken(ctx context.Context) error {
	c.tokenMu.RLock()
	hasToken := c.token != ""
	c.tokenMu.RUnlock()

	if hasToken {
		return nil
	}
	return c.refreshToken(ctx, "")
}

// refreshToken performs a serialised re-authentication with a double-check
// pattern.
func (c *Client) refreshToken(ctx context.Context, oldToken string) error {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()

	c.tokenMu.RLock()
	current := c.token
	c.tokenMu.RUnlock()

	if current != oldToken {
		return nil // already refreshed
	}

	return c.authenticate(ctx)
}

// getToken returns the current bearer token.
func (c *Client) getToken() string {
	c.tokenMu.RLock()
	defer c.tokenMu.RUnlock()
	return c.token
}

// ---------------------------------------------------------------------------
// Core HTTP
// ---------------------------------------------------------------------------

var errTVDBNotFound = errors.New("tvdb: HTTP 404")

// noTranslationMessage is in the message of TVDB's 404 for a translation it
// doesn't have: "NotFoundException: error fetching translation".
const noTranslationMessage = "NotFoundException"

// doGet executes a GET request against the TVDB API with rate limiting,
// Bearer token auth, automatic 401 refresh, and JSON decoding into dest.
func (c *Client) doGet(ctx context.Context, path string, dest any) error {
	_, err := c.doGetSized(ctx, path, dest)
	return err
}

// doGetSized is doGet for an answer a byte-limited cache keeps. It also returns
// the size of the answer, which is close to the memory its decoded form takes.
func (c *Client) doGetSized(ctx context.Context, path string, dest any) (int, error) {
	var counted countingReader
	err := c.get(ctx, path, func(body io.Reader) error {
		counted = countingReader{reader: io.LimitReader(body, maxResponseBody)}
		return json.NewDecoder(&counted).Decode(dest)
	})
	return counted.size, err
}

type countingReader struct {
	reader io.Reader
	size   int
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	r.size += n
	return n, err
}

func (c *Client) get(ctx context.Context, path string, decode func(io.Reader) error) error {
	authRetries := 0
	var backpressure time.Duration

	for attempt := 0; attempt <= maxRetries; attempt++ {
		// Read the transport and its token afresh on every attempt: switching
		// proxy settings clears the token, and a retry must go to the upstream
		// that the next login authenticates against.
		if err := c.ensureToken(ctx); err != nil {
			return err
		}
		baseURL, proxyMode := c.transport()
		reqURL := baseURL + path

		// Every HTTP attempt, retries included, goes through the rate limiter.
		if err := c.waitRateLimit(ctx); err != nil {
			return err
		}

		tok := c.getToken()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
		if err != nil {
			return fmt.Errorf("tvdb: create request: %w", err)
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("tvdb: request failed: %w", err)
		}

		// 401 Unauthorized — refresh token and retry once.
		if resp.StatusCode == http.StatusUnauthorized {
			resp.Body.Close()
			authRetries++
			if authRetries > 1 {
				return fmt.Errorf("tvdb: authentication failed after token refresh")
			}
			if err := c.refreshToken(ctx, tok); err != nil {
				return fmt.Errorf("tvdb: token refresh failed: %w", err)
			}
			attempt--
			continue
		}

		// The Silo metadata proxy answers overload with 503 or 429 plus a
		// Retry-After. That is admission backpressure, not an upstream failure,
		// so wait as long as it asks, for as long as the caller's deadline
		// allows, instead of giving up after maxRetries. Without a usable
		// Retry-After the direct-mode handling below applies.
		if proxyMode && (resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusTooManyRequests) {
			if delay, ok := retryAfterDelay(resp.Header.Get("Retry-After"), time.Now()); ok {
				_ = resp.Body.Close()
				wait := delay + time.Duration(rand.Int64N(int64(proxyRetryJitter)))
				deadlineErr := func() error {
					return fmt.Errorf("tvdb: metadata proxy HTTP %d and Retry-After %s would exceed caller deadline", resp.StatusCode, delay)
				}
				clearWait, ok := checkWaitBudget(ctx, wait, deadlineErr)
				if !ok {
					return deadlineErr()
				}
				if backpressure+wait > c.proxyBackpressureBudget {
					clearWait()
					return fmt.Errorf("tvdb: metadata proxy HTTP %d still busy after waiting %s", resp.StatusCode, backpressure.Round(time.Second))
				}
				backpressure += wait
				slog.Debug("tvdb: metadata proxy busy, waiting for Retry-After",
					"path", path,
					"status", resp.StatusCode,
					"retry_after", delay.String(),
					"wait", wait.String(),
				)
				timer := time.NewTimer(wait)
				select {
				case <-timer.C:
					clearWait()
				case <-ctx.Done():
					timer.Stop()
					clearWait()
					return ctx.Err()
				}
				attempt-- // backpressure waits do not use up maxRetries
				continue
			}
		}

		// 429 Too Many Requests.
		if resp.StatusCode == http.StatusTooManyRequests {
			resp.Body.Close()
			retryAfter := resp.Header.Get("Retry-After")
			if attempt < maxRetries {
				backoff := retryAfterOrDefault(resp, attempt)
				slog.Warn("tvdb: rate limited by API, backing off",
					"path", path,
					"attempt", attempt+1,
					"retry_after_header", retryAfter,
					"backoff", backoff.String(),
				)
				select {
				case <-time.After(backoff):
				case <-ctx.Done():
					return ctx.Err()
				}
				continue
			}
			slog.Error("tvdb: rate limited after max retries",
				"path", path,
				"retries", maxRetries,
				"retry_after_header", retryAfter,
			)
			return fmt.Errorf("tvdb: rate limited after %d retries", maxRetries)
		}

		// 5xx — retry with exponential backoff.
		if resp.StatusCode >= 500 {
			resp.Body.Close()
			if attempt < maxRetries {
				backoff := time.Duration(1<<attempt) * time.Second
				select {
				case <-time.After(backoff):
				case <-ctx.Done():
					return ctx.Err()
				}
				continue
			}
			return fmt.Errorf("tvdb: server error %d after %d retries", resp.StatusCode, maxRetries)
		}

		// 4xx — client error, no retry.
		if resp.StatusCode >= 400 {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
			resp.Body.Close()
			statusErr := errTVDBNotFound
			if resp.StatusCode != http.StatusNotFound {
				statusErr = fmt.Errorf("tvdb: HTTP %d", resp.StatusCode)
			}
			var apiErr apiError
			if err := json.Unmarshal(body, &apiErr); err == nil && apiErr.Message != "" {
				return fmt.Errorf("%w: %s", statusErr, apiErr.Message)
			}
			return statusErr
		}

		// 2xx — decode response.
		decodeErr := decode(resp.Body)
		resp.Body.Close()
		if decodeErr != nil {
			return fmt.Errorf("tvdb: decode response: %w", decodeErr)
		}
		return nil
	}
	return fmt.Errorf("tvdb: max retries exceeded")
}

// waitRateLimit waits for a rate-limiter token while preserving per-waiter
// deadline checks on coalesced cache fetches.
func (c *Client) waitRateLimit(ctx context.Context) error {
	r, clearWait, err := c.reserveRateSlot(ctx)
	if err != nil || r == nil {
		return err
	}
	defer clearWait()
	timer := time.NewTimer(r.Delay())
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		r.Cancel()
		return ctx.Err()
	}
}

// CancelAt cannot fully restore a rejected reservation if a later one
// already exists. Both ordinary and coalesced requests must finish checking
// their deadlines before the next request can reserve a slot.
func (c *Client) reserveRateSlot(ctx context.Context) (*rate.Reservation, func(), error) {
	select {
	case c.rateGate <- struct{}{}:
		defer func() { <-c.rateGate }()
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	now := time.Now()
	r := c.limiter.ReserveN(now, 1)
	if !r.OK() {
		return nil, nil, fmt.Errorf("tvdb: rate limiter burst %d cannot serve request", c.limiter.Burst())
	}
	delay := r.DelayFrom(now)
	if delay == 0 {
		return nil, nil, nil
	}
	deadlineErr := func() error {
		return fmt.Errorf("rate: Wait(n=1) would exceed context deadline")
	}
	if delay != rate.InfDuration {
		if clearWait, ok := checkWaitBudget(ctx, delay, deadlineErr); ok {
			return r, clearWait, nil
		}
	}
	r.CancelAt(now)
	return nil, nil, deadlineErr()
}

// retryAfterOrDefault parses the Retry-After header (seconds) or falls back
// to exponential backoff.
func retryAfterOrDefault(resp *http.Response, attempt int) time.Duration {
	if val := resp.Header.Get("Retry-After"); val != "" {
		if secs, err := strconv.Atoi(val); err == nil && secs > 0 {
			return time.Duration(secs) * time.Second
		}
	}
	return time.Duration(1<<attempt) * time.Second
}

// retryAfterDelay parses a Retry-After value given either in seconds or as an
// HTTP-date. It reports false when the value is absent, malformed, or does not
// ask for a positive wait. Waits are capped at maxProxyRetryAfter.
func retryAfterDelay(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	var delay time.Duration
	if secs, err := strconv.ParseInt(value, 10, 64); err == nil {
		// Clamp before converting so a huge value cannot overflow Duration.
		delay = time.Duration(min(secs, int64(maxProxyRetryAfter/time.Second))) * time.Second
	} else if at, err := http.ParseTime(value); err == nil {
		delay = at.Sub(now)
	}
	if delay <= 0 {
		return 0, false
	}
	return min(delay, maxProxyRetryAfter), true
}

// ---------------------------------------------------------------------------
// Public endpoint methods
// ---------------------------------------------------------------------------

// Search searches TVDB for entities matching the query.
func (c *Client) Search(ctx context.Context, query, mediaType string) ([]SearchResult, error) {
	path := "/search?query=" + url.QueryEscape(query)
	if mediaType != "" {
		path += "&type=" + url.QueryEscape(mediaType)
	}
	var resp apiResponse[[]SearchResult]
	if err := c.doGet(ctx, path, &resp); err != nil {
		return nil, err
	}
	return resp.Data, nil
}

// SearchByRemoteID looks up TVDB entities by an external ID (e.g. IMDb ID).
func (c *Client) SearchByRemoteID(ctx context.Context, remoteID string) ([]RemoteIDResult, error) {
	path := "/search/remoteid/" + url.PathEscape(remoteID)
	var resp apiResponse[[]RemoteIDResult]
	if err := c.doGet(ctx, path, &resp); err != nil {
		return nil, err
	}
	return resp.Data, nil
}

// GetPersonExtended fetches the extended record for a person.
func (c *Client) GetPersonExtended(ctx context.Context, id int) (*PeopleExtendedRecord, error) {
	path := fmt.Sprintf("/people/%d/extended?meta=translations", id)
	var resp apiResponse[PeopleExtendedRecord]
	if err := c.doGet(ctx, path, &resp); err != nil {
		return nil, err
	}
	return &resp.Data, nil
}

// GetSeriesExtended fetches the extended record for a series, including
// translations (needed to resolve preferred-language titles and overviews).
func (c *Client) GetSeriesExtended(ctx context.Context, id int) (*SeriesExtendedRecord, error) {
	return c.seriesExtendedCache.getOrFetch(ctx, id, func(fetchCtx context.Context) (*SeriesExtendedRecord, error) {
		path := fmt.Sprintf("/series/%d/extended?meta=translations", id)
		var resp apiResponse[SeriesExtendedRecord]
		size, err := c.doGetSized(fetchCtx, path, &resp)
		if err != nil {
			return nil, err
		}
		resp.Data.size = size
		return &resp.Data, nil
	})
}

// GetMovieExtended fetches the extended record for a movie, including
// translations (needed because movie records don't have an inline overview).
func (c *Client) GetMovieExtended(ctx context.Context, id int) (*MovieExtendedRecord, error) {
	if id <= 0 {
		return nil, fmt.Errorf("tvdb: invalid movie ID %d", id)
	}
	// Decoded cast and artwork arrays can be much larger than the JSON.
	// Retain only the validated bytes. Each caller owns its decoded record.
	var movie apiResponse[MovieExtendedRecord]
	raw, err := c.movieExtendedCache.getOrFetchConditional(ctx, id, func(fetchCtx context.Context) ([]byte, bool, error) {
		path := fmt.Sprintf("/movies/%d/extended?meta=translations", id)
		var data []byte
		err := c.get(fetchCtx, path, func(body io.Reader) error {
			var err error
			data, err = io.ReadAll(io.LimitReader(body, maxResponseBody+1))
			if err != nil {
				return err
			}
			if len(data) > maxResponseBody {
				return fmt.Errorf("movie response exceeds %d bytes", maxResponseBody)
			}
			return json.Unmarshal(data, &movie)
		})
		if err != nil {
			return nil, false, err
		}
		if movie.Status != "success" || movie.Data.ID != id {
			return nil, false, fmt.Errorf("tvdb: invalid response for movie %d", id)
		}
		// A titleless response may still provide artwork or an ID for a
		// translation lookup. Let this request use it, then fetch afresh.
		if strings.TrimSpace(movie.Data.Name) == "" {
			if name, _ := defaultMovieTitle(movie.Data.Translations); name == "" {
				return data, false, nil
			}
		}
		return bytes.Clone(bytes.TrimSpace(data)), true, nil
	})
	if err != nil {
		return nil, err
	}
	// The caller that did the fetch already decoded the response. Cache
	// hits and other waiters on that fetch receive the same validated JSON.
	if movie.Data.ID == 0 {
		if err := json.Unmarshal(raw, &movie); err != nil {
			return nil, fmt.Errorf("tvdb: decode cached movie: %w", err)
		}
	}
	return &movie.Data, nil
}

// GetSeasonExtended fetches the extended record for a season including
// episodes and translations.
func (c *Client) GetSeasonExtended(ctx context.Context, id int) (*SeasonExtendedRecord, error) {
	path := fmt.Sprintf("/seasons/%d/extended?meta=translations", id)
	var resp apiResponse[SeasonExtendedRecord]
	if err := c.doGet(ctx, path, &resp); err != nil {
		return nil, err
	}
	return &resp.Data, nil
}

// getTranslation fetches one translation, or errTVDBNotFound when there is
// none. TVDB's answers are cached, "none" included; a failure is not. Callers
// share the record and must not change it.
func (c *Client) getTranslation(ctx context.Context, path string) (*TranslationRecord, error) {
	translation, err := c.translationCache.getOrFetchConditional(ctx, path, func(fetchCtx context.Context) (*TranslationRecord, bool, error) {
		var resp apiResponse[TranslationRecord]
		err := c.doGet(fetchCtx, path, &resp)
		if errors.Is(err, errTVDBNotFound) {
			// Any other 404 can come from a gateway and proves nothing.
			return nil, strings.Contains(err.Error(), noTranslationMessage), nil
		}
		if err != nil {
			return nil, false, err
		}
		hasText := resp.Data.Name != "" || resp.Data.Overview != ""
		return &resp.Data, resp.Status == "success" && hasText, nil
	})
	if err == nil && translation == nil {
		return nil, errTVDBNotFound
	}
	return translation, err
}

// GetSeriesTranslation fetches a single-language translation for a series.
// Use TVDB's language code, including regional codes like pt and zhtw.
func (c *Client) GetSeriesTranslation(ctx context.Context, id int, lang3 string) (*TranslationRecord, error) {
	return c.getTranslation(ctx, fmt.Sprintf("/series/%d/translations/%s", id, url.PathEscape(lang3)))
}

// GetMovieTranslation fetches a single-language translation for a movie.
func (c *Client) GetMovieTranslation(ctx context.Context, id int, lang3 string) (*TranslationRecord, error) {
	return c.getTranslation(ctx, fmt.Sprintf("/movies/%d/translations/%s", id, url.PathEscape(lang3)))
}

// GetSeasonTranslation fetches a single-language translation for a season.
func (c *Client) GetSeasonTranslation(ctx context.Context, id int, lang3 string) (*TranslationRecord, error) {
	return c.getTranslation(ctx, fmt.Sprintf("/seasons/%d/translations/%s", id, url.PathEscape(lang3)))
}

// GetEpisodeTranslation fetches a single-language translation for an episode.
func (c *Client) GetEpisodeTranslation(ctx context.Context, id int, lang3 string) (*TranslationRecord, error) {
	return c.getTranslation(ctx, fmt.Sprintf("/episodes/%d/translations/%s", id, url.PathEscape(lang3)))
}

// ---------------------------------------------------------------------------
// Bulk episodes (replaces the per-episode translation N+1)
// ---------------------------------------------------------------------------

// GetSeriesEpisodes fetches one page of a series' episodes for the given
// season-type. When lang3 is "" the base (series original-language) list is
// returned; when lang3 is a 3-letter ISO-639-2 code the translated list is
// returned. It returns the page's data plus pagination links (nil if absent).
func (c *Client) GetSeriesEpisodes(ctx context.Context, id int, seasonType, lang3 string, page int) (*SeriesEpisodesData, *links, error) {
	var path string
	if lang3 == "" {
		path = fmt.Sprintf("/series/%d/episodes/%s?page=%d", id, url.PathEscape(seasonType), page)
	} else {
		path = fmt.Sprintf("/series/%d/episodes/%s/%s?page=%d", id, url.PathEscape(seasonType), url.PathEscape(lang3), page)
	}
	var resp apiResponse[SeriesEpisodesData]
	size, err := c.doGetSized(ctx, path, &resp)
	if err != nil {
		return nil, nil, err
	}
	resp.Data.size = size
	return &resp.Data, resp.Links, nil
}

// getAllSeriesEpisodes returns every episode for a series/season-type/language,
// assembling all pages of the bulk endpoint. Results are memoised for
// episodesCacheTTL keyed by (series, season-type, language) so that a series'
// per-season refresh pass shares a single fetch, and so a series with no
// translations is not re-fetched per season (negative caching).
func (c *Client) getAllSeriesEpisodes(ctx context.Context, id int, seasonType, lang3 string) (*seriesEpisodes, error) {
	key := fmt.Sprintf("%d|%s|%s", id, seasonType, lang3)
	return c.episodesCache.getOrFetch(ctx, key, func(fetchCtx context.Context) (*seriesEpisodes, error) {
		var list seriesEpisodes
		for page := 0; page < maxEpisodePages; page++ {
			data, lnks, err := c.GetSeriesEpisodes(fetchCtx, id, seasonType, lang3, page)
			if err != nil {
				return nil, err
			}
			if page == 0 {
				list.series = data.Series
			}
			list.episodes = append(list.episodes, data.Episodes...)
			list.size += data.size
			if len(data.Episodes) == 0 || lnks == nil || lnks.Next == nil || *lnks.Next == "" {
				break
			}
		}
		return &list, nil
	})
}
