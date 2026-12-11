package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/time/rate"
)

func TestNewClientConfiguresIdleConnectionPool(t *testing.T) {
	t.Parallel()

	client := NewClient(50)
	tr, ok := client.httpClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("httpClient.Transport = %T, want *http.Transport", client.httpClient.Transport)
	}
	if tr == http.DefaultTransport {
		t.Fatal("client transport aliases http.DefaultTransport")
	}
	if tr.MaxIdleConnsPerHost != httpMaxIdlePerHost {
		t.Fatalf("MaxIdleConnsPerHost = %d, want %d", tr.MaxIdleConnsPerHost, httpMaxIdlePerHost)
	}
	if tr.MaxIdleConns != httpMaxIdleConns {
		t.Fatalf("MaxIdleConns = %d, want %d", tr.MaxIdleConns, httpMaxIdleConns)
	}
}

func TestClientCoalescesConcurrentSeriesEpisodesAndCachesMovies(t *testing.T) {
	t.Parallel()

	var (
		seriesCalls   atomic.Int32
		episodesCalls atomic.Int32
		movieCalls    atomic.Int32
	)
	episodesStarted := make(chan struct{})
	episodesRelease := make(chan struct{})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/login":
			_, _ = w.Write([]byte(`{"status":"success","data":{"token":"tok"}}`))
		case "/series/81189/extended":
			seriesCalls.Add(1)
			_ = json.NewEncoder(w).Encode(apiResponse[SeriesExtendedRecord]{
				Status: "success",
				Data:   SeriesExtendedRecord{SeriesBaseRecord: SeriesBaseRecord{ID: 81189, Name: "Test Show"}},
			})
		case "/series/81189/episodes/official":
			if episodesCalls.Add(1) == 1 {
				close(episodesStarted)
			}
			<-episodesRelease
			_ = json.NewEncoder(w).Encode(apiResponse[SeriesEpisodesData]{
				Status: "success",
				Data: SeriesEpisodesData{
					Series:   SeriesBaseRecord{ID: 81189, Name: "Test Show"},
					Episodes: []EpisodeBaseRecord{{ID: 1, SeasonNumber: 1, Number: 1, Name: "Pilot"}},
				},
			})
		case "/movies/550/extended":
			movieCalls.Add(1)
			_ = json.NewEncoder(w).Encode(apiResponse[MovieExtendedRecord]{
				Status: "success",
				Data:   MovieExtendedRecord{MovieBaseRecord: MovieBaseRecord{ID: 550, Name: "Test Movie"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := NewClient(1000)
	client.SetBaseURL(server.URL)

	// Eight concurrent season fetches share one bulk episode request.
	const callers = 8
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := client.getAllSeriesEpisodes(context.Background(), 81189, officialSeasonType, "")
			if err != nil {
				errs <- err
				return
			}
			if len(res.episodes) != 1 {
				errs <- errors.New("missing episodes")
			}
		}()
	}

	<-episodesStarted
	key := "81189|official|"
	for {
		client.episodesCache.mu.Lock()
		c := client.episodesCache.inflight[key]
		w := 0
		if c != nil {
			w = len(c.waiters)
		}
		client.episodesCache.mu.Unlock()
		if w == callers {
			break
		}
		time.Sleep(time.Millisecond)
	}
	close(episodesRelease)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if got := episodesCalls.Load(); got != 1 {
		t.Fatalf("bulk episodes HTTP calls = %d, want 1 across %d concurrent callers", got, callers)
	}

	// Movie extended responses are cached and cleared on upstream switch.
	for range 3 {
		m, err := client.GetMovieExtended(context.Background(), 550)
		if err != nil || m.Name != "Test Movie" {
			t.Fatalf("GetMovieExtended = (%+v, %v)", m, err)
		}
	}
	if got := movieCalls.Load(); got != 1 {
		t.Fatalf("movieCalls = %d, want 1", got)
	}
	if _, err := client.GetSeriesExtended(context.Background(), 81189); err != nil {
		t.Fatalf("GetSeriesExtended: %v", err)
	}
	if got := seriesCalls.Load(); got != 1 {
		t.Fatalf("seriesCalls = %d, want 1", got)
	}

	// Switching base URL clears movie, series, and episode caches.
	client.SetBaseURL(server.URL + "/")
	if client.movieExtendedCache.len() != 0 || client.seriesExtendedCache.len() != 0 || client.episodesCache.len() != 0 {
		t.Fatalf("caches not cleared on base URL change: movie=%d series=%d episodes=%d",
			client.movieExtendedCache.len(), client.seriesExtendedCache.len(), client.episodesCache.len())
	}
}

func TestMovieCacheRetriesInvalidResponses(t *testing.T) {
	t.Parallel()
	const valid = `{"status":"success","data":{"id":42,"name":"Recovered"}}`
	for name, reply := range map[string]string{
		"empty":     `{}`,
		"null data": `{"status":"success","data":null}`,
		"no status": `{"data":{"id":42}}`,
		"failure":   `{"status":"failure","data":{"id":42}}`,
		"wrong id":  `{"status":"success","data":{"id":43,"name":"Not it"}}`,
		"id only":   `{"status":"success","data":{"id":42}}`,
		"malformed": valid + "!",
	} {
		t.Run(name, func(t *testing.T) {
			client := NewClient(100)
			transport := &movieTransport{firstReply: reply}
			client.httpClient.Transport = transport
			if movie, err := client.GetMovieExtended(t.Context(), 42); err == nil || movie != nil {
				t.Fatalf("invalid reply yielded movie %+v, error %v", movie, err)
			}
			for range 2 {
				movie, err := client.GetMovieExtended(t.Context(), 42)
				if err != nil || movie == nil || movie.ID != 42 || movie.Image != "poster.jpg" {
					t.Fatalf("retry yielded movie %+v, error %v", movie, err)
				}
			}
			if got := transport.gets; got != 2 {
				t.Fatalf("got %d requests, want one failed request and one cached success", got)
			}
		})
	}
}

type movieTransport struct {
	gets       int
	firstReply string
}

func (m *movieTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body := `{"status":"success","data":{"token":"test"}}`
	if req.Method == http.MethodGet {
		m.gets++
		id := strings.TrimSuffix(strings.TrimPrefix(req.URL.Path, "/v4/movies/"), "/extended")
		body = `{"status":"success","data":{"id":` + id + `,"image":"poster.jpg"}}`
		if m.gets == 1 && m.firstReply != "" {
			body = m.firstReply
		}
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestMovieCacheReturnsIndependentRecords(t *testing.T) {
	client := NewClient(100)
	transport := &movieTransport{firstReply: `{"status":"success","data":{"id":42,"name":"Feature","characters":[{"name":"Actor"}]}}`}
	client.httpClient.Transport = transport
	first, err := client.GetMovieExtended(t.Context(), 42)
	if err != nil {
		t.Fatal(err)
	}
	first.Characters[0].Name = "changed"
	second, err := client.GetMovieExtended(t.Context(), 42)
	if err != nil || second.Characters[0].Name != "Actor" || transport.gets != 1 {
		t.Fatalf("cached movie reused the decoded record or refetched it: %+v, %v, requests %d", second, err, transport.gets)
	}
}

func TestMovieCacheByteLimitAndIdleExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := NewClient(100)
		transport := new(movieTransport)
		client.httpClient.Transport = transport
		cache := client.movieExtendedCache
		cache.maxBytes = 100 // One response fits, two exceed the limit.
		get := func(id int) {
			t.Helper()
			if movie, err := client.GetMovieExtended(t.Context(), id); err != nil || movie == nil || movie.ID != id {
				t.Fatalf("movie %d = %+v, error %v", id, movie, err)
			}
		}
		get(1)
		time.Sleep(time.Minute)
		get(2)
		get(2)
		if cache.len() != 1 || transport.gets != 2 {
			t.Fatalf("cache has %d entries after %d requests, want only the second movie cached", cache.len(), transport.gets)
		}
		// The first entry's expiry must not discard its replacement.
		time.Sleep(movieExtendedCacheTTL - time.Minute)
		synctest.Wait()
		if cache.len() != 1 {
			t.Fatal("the second movie expired early")
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if cache.len() != 0 {
			t.Fatal("idle movie cache retained an expired record")
		}
	})
}

func TestResponseCacheWaiterCancellation(t *testing.T) {
	t.Parallel()

	t.Run("canceling one waiter keeps shared fetch running for remaining waiter", func(t *testing.T) {
		t.Parallel()
		cache := newResponseCache[string, string](5*time.Minute, 16)
		started := make(chan struct{})
		release := make(chan struct{})

		ctxA, cancelA := context.WithCancel(context.Background())
		defer cancelA()
		errA := make(chan error, 1)
		go func() {
			_, err := cache.getOrFetch(ctxA, "k", func(fetchCtx context.Context) (string, error) {
				close(started)
				select {
				case <-release:
					return "ok", nil
				case <-fetchCtx.Done():
					return "", fetchCtx.Err()
				}
			})
			errA <- err
		}()

		<-started
		resB := make(chan string, 1)
		errB := make(chan error, 1)
		go func() {
			v, err := cache.getOrFetch(context.Background(), "k", func(context.Context) (string, error) {
				return "unexpected", nil
			})
			resB <- v
			errB <- err
		}()

		for {
			cache.mu.Lock()
			c := cache.inflight["k"]
			w := 0
			if c != nil {
				w = len(c.waiters)
			}
			cache.mu.Unlock()
			if w == 2 {
				break
			}
			time.Sleep(time.Millisecond)
		}

		cancelA()
		if err := <-errA; !errors.Is(err, context.Canceled) {
			t.Fatalf("waiter A error = %v, want context.Canceled", err)
		}
		close(release)
		if err := <-errB; err != nil {
			t.Fatalf("waiter B error = %v, want nil", err)
		}
		if got := <-resB; got != "ok" {
			t.Fatalf("waiter B value = %q, want ok", got)
		}
	})

	t.Run("canceling sole waiter cancels shared fetch", func(t *testing.T) {
		t.Parallel()
		cache := newResponseCache[string, string](5*time.Minute, 16)
		started := make(chan struct{})
		canceled := make(chan struct{})

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := cache.getOrFetch(ctx, "sole", func(fetchCtx context.Context) (string, error) {
				close(started)
				<-fetchCtx.Done()
				close(canceled)
				return "", fetchCtx.Err()
			})
			done <- err
		}()

		<-started
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
		<-canceled
	})
}

func TestResponseCacheAbandonedFetchDoesNotOverwriteReplacement(t *testing.T) {
	t.Parallel()

	t.Run("late completion from abandoned fetch preserves replacement cache entry", func(t *testing.T) {
		t.Parallel()
		cache := newResponseCache[string, string](5*time.Minute, 16)
		startedA := make(chan struct{})
		releaseA := make(chan struct{})

		ctxA, cancelA := context.WithCancel(context.Background())
		errA := make(chan error, 1)
		go func() {
			_, err := cache.getOrFetch(ctxA, "k", func(context.Context) (string, error) {
				close(startedA)
				<-releaseA
				return "stale", nil
			})
			errA <- err
		}()

		<-startedA
		cache.mu.Lock()
		callA := cache.inflight["k"]
		cache.mu.Unlock()
		if callA == nil {
			t.Fatal("expected callA to be inflight")
		}

		cancelA()
		if err := <-errA; !errors.Is(err, context.Canceled) {
			t.Fatalf("waiter A error = %v, want context.Canceled", err)
		}

		gotB, err := cache.getOrFetch(context.Background(), "k", func(context.Context) (string, error) {
			return "fresh", nil
		})
		if err != nil || gotB != "fresh" {
			t.Fatalf("waiter B = (%q, %v), want (fresh, nil)", gotB, err)
		}

		close(releaseA)
		<-callA.done

		gotC, err := cache.getOrFetch(context.Background(), "k", func(context.Context) (string, error) {
			t.Fatal("unexpected cache miss after replacement populated entry")
			return "unexpected", nil
		})
		if err != nil || gotC != "fresh" {
			t.Fatalf("cached value = (%q, %v), want (fresh, nil)", gotC, err)
		}
	})

	t.Run("late completion from abandoned fetch does not populate empty cache", func(t *testing.T) {
		t.Parallel()
		cache := newResponseCache[string, string](5*time.Minute, 16)
		started := make(chan struct{})
		release := make(chan struct{})

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, err := cache.getOrFetch(ctx, "k", func(context.Context) (string, error) {
				close(started)
				<-release
				return "stale", nil
			})
			errCh <- err
		}()

		<-started
		cache.mu.Lock()
		call := cache.inflight["k"]
		cache.mu.Unlock()
		if call == nil {
			t.Fatal("expected call to be inflight")
		}

		cancel()
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("waiter error = %v, want context.Canceled", err)
		}

		close(release)
		<-call.done

		if got := cache.len(); got != 0 {
			t.Fatalf("cache.len() = %d, want 0 after abandoned fetch completed", got)
		}
	})
}

func TestCachedFetchProxyBackpressureDeadline(t *testing.T) {
	t.Parallel()

	t.Run("single waiter fails fast when Retry-After exceeds deadline", func(t *testing.T) {
		t.Parallel()
		server, gets := newBackpressureServer(t, "30", http.StatusServiceUnavailable)
		c := NewClient(1000)
		if err := c.SetProxyURL(server.URL); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		start := time.Now()
		_, err := c.GetSeriesExtended(ctx, 81189)
		if err == nil || !strings.Contains(err.Error(), "would exceed caller deadline") {
			t.Fatalf("GetSeriesExtended err = %v, want caller deadline backpressure error", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("GetSeriesExtended waited %v instead of failing fast", elapsed)
		}
		if got := gets.Load(); got != 1 {
			t.Fatalf("GET attempts = %d, want 1", got)
		}
		if got := c.seriesExtendedCache.len(); got != 0 {
			t.Fatalf("seriesExtendedCache.len() = %d, want 0", got)
		}
	})

	t.Run("short-deadline waiter fails fast while coalesced longer-deadline waiter succeeds", func(t *testing.T) {
		t.Parallel()
		var gets atomic.Int32
		firstStarted := make(chan struct{})
		releaseFirst := make(chan struct{})

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"status":"success","data":{"token":"silo-metadata-proxy"}}`))
				return
			}
			if gets.Add(1) == 1 {
				close(firstStarted)
				<-releaseFirst
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"success","data":{"id":81189,"name":"Breaking Bad"}}`))
		}))
		t.Cleanup(server.Close)

		c := NewClient(1000)
		if err := c.SetProxyURL(server.URL); err != nil {
			t.Fatal(err)
		}

		ctxShort, cancelShort := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancelShort()
		shortErr := make(chan error, 1)
		shortElapsed := make(chan time.Duration, 1)
		go func() {
			start := time.Now()
			_, err := c.GetSeriesExtended(ctxShort, 81189)
			shortElapsed <- time.Since(start)
			shortErr <- err
		}()

		<-firstStarted

		ctxLong, cancelLong := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancelLong()
		type result struct {
			series *SeriesExtendedRecord
			err    error
		}
		longRes := make(chan result, 1)
		go func() {
			s, err := c.GetSeriesExtended(ctxLong, 81189)
			longRes <- result{series: s, err: err}
		}()

		for {
			c.seriesExtendedCache.mu.Lock()
			call := c.seriesExtendedCache.inflight[81189]
			w := 0
			if call != nil {
				w = len(call.waiters)
			}
			c.seriesExtendedCache.mu.Unlock()
			if w == 2 {
				break
			}
			time.Sleep(time.Millisecond)
		}

		close(releaseFirst)

		err := <-shortErr
		elapsed := <-shortElapsed
		if err == nil || !strings.Contains(err.Error(), "would exceed caller deadline") {
			t.Fatalf("short waiter err = %v, want caller deadline backpressure error", err)
		}
		if elapsed >= 450*time.Millisecond {
			t.Fatalf("short waiter took %v, expected immediate failure on Retry-After", elapsed)
		}

		res := <-longRes
		if res.err != nil {
			t.Fatalf("long waiter err = %v, want nil", res.err)
		}
		if res.series == nil || res.series.Name != "Breaking Bad" {
			t.Fatalf("long waiter series = %+v, want Breaking Bad", res.series)
		}
		if got := gets.Load(); got != 2 {
			t.Fatalf("GET attempts = %d, want 2", got)
		}
		if got := c.seriesExtendedCache.len(); got != 1 {
			t.Fatalf("seriesExtendedCache.len() = %d, want 1", got)
		}
	})

	t.Run("waiter joining mid-backoff with shorter deadline fails fast", func(t *testing.T) {
		t.Parallel()
		server, gets := newBackpressureServer(t, "1", http.StatusServiceUnavailable)
		c := NewClient(1000)
		if err := c.SetProxyURL(server.URL); err != nil {
			t.Fatal(err)
		}

		ctxLong, cancelLong := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancelLong()
		longErr := make(chan error, 1)
		go func() {
			_, err := c.GetSeriesExtended(ctxLong, 81189)
			longErr <- err
		}()

		for {
			c.seriesExtendedCache.mu.Lock()
			call := c.seriesExtendedCache.inflight[81189]
			waiting := call != nil && !call.waitUntil.IsZero()
			c.seriesExtendedCache.mu.Unlock()
			if waiting {
				break
			}
			time.Sleep(time.Millisecond)
		}

		ctxShort, cancelShort := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancelShort()
		start := time.Now()
		_, err := c.GetSeriesExtended(ctxShort, 81189)
		if err == nil || !strings.Contains(err.Error(), "would exceed caller deadline") {
			t.Fatalf("joining short waiter err = %v, want caller deadline backpressure error", err)
		}
		if elapsed := time.Since(start); elapsed >= 150*time.Millisecond {
			t.Fatalf("joining short waiter waited %v instead of failing fast", elapsed)
		}

		if err := <-longErr; err != nil {
			t.Fatalf("long waiter err = %v, want nil", err)
		}
		if got := gets.Load(); got != 2 {
			t.Fatalf("GET attempts = %d, want 2", got)
		}
	})

	t.Run("coalesced rate-limiter wait fails fast when delay exceeds deadline", func(t *testing.T) {
		t.Parallel()
		var gets atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost {
				_, _ = w.Write([]byte(`{"status":"success","data":{"token":"tok"}}`))
				return
			}
			gets.Add(1)
			_, _ = w.Write([]byte(`{"status":"success","data":{"id":550,"name":"Test Movie"}}`))
		}))
		t.Cleanup(server.Close)

		c := NewClient(1000)
		c.SetBaseURL(server.URL)
		// Pre-authenticate so the rate limiter is exercised on the GET request.
		if err := c.authenticate(context.Background()); err != nil {
			t.Fatalf("authenticate: %v", err)
		}
		c.limiter = rate.NewLimiter(rate.Every(10*time.Second), 1)
		// Drain the single burst token so the next request requires ~10s wait.
		if !c.limiter.Allow() {
			t.Fatal("expected initial limiter token")
		}

		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := c.GetMovieExtended(ctx, 550)
		if err == nil || !strings.Contains(err.Error(), "would exceed context deadline") {
			t.Fatalf("GetMovieExtended err = %v, want rate limiter deadline error", err)
		}
		if elapsed := time.Since(start); elapsed >= 250*time.Millisecond {
			t.Fatalf("GetMovieExtended waited %v instead of failing fast", elapsed)
		}
		if got := gets.Load(); got != 0 {
			t.Fatalf("GET attempts = %d, want 0", got)
		}
	})
}
