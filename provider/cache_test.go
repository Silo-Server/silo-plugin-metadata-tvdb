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

func waitForCacheWaiters[K comparable, V any](t *testing.T, cache *responseCache[K, V], key K, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		cache.mu.Lock()
		got := 0
		if call := cache.inflight[key]; call != nil {
			got = len(call.waiters)
		}
		cache.mu.Unlock()
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("cache key %v has %d waiters, want %d", key, got, want)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestClientCoalescesConcurrentSeriesEpisodesAndCachesMovies(t *testing.T) {
	t.Parallel()

	var (
		seriesCalls   atomic.Int32
		episodesCalls atomic.Int32
		movieCalls    atomic.Int32
	)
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
			episodesCalls.Add(1)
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
	unblock := sync.OnceFunc(func() { close(episodesRelease) })
	defer unblock()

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

	waitForCacheWaiters(t, client.episodesCache, "81189|official|", callers)
	unblock()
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
		body = `{"status":"success","data":{"id":` + id + `,"name":"Recovered","image":"poster.jpg"}}`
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
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()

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

		waitForCacheWaiters(t, cache, "k", 2)
		cancelA()
		if err := <-errA; !errors.Is(err, context.Canceled) {
			t.Fatalf("waiter A error = %v, want context.Canceled", err)
		}
		unblock()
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
			return "", errors.New("unexpected cache miss after replacement populated entry")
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

type backoffTransport struct {
	release <-chan struct{}
	gets    int
}

func (m *backoffTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body := `{"status":"success","data":{"token":"test"}}`
	if req.Method == http.MethodGet {
		m.gets++
		if m.gets == 1 {
			<-m.release
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{"Retry-After": {"1"}}, Body: http.NoBody}, nil
		}
		body = `{"status":"success","data":{"id":81189,"name":"Breaking Bad"}}`
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestRejectedRateWaitPreservesNextSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := NewClient(1)
		if !client.limiter.Allow() {
			t.Fatal("expected initial token")
		}
		// Start a second request while the first is checking its waiters.
		// Only the first slot (1s) fits the second request's deadline.
		next, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
		defer cancel()
		done := make(chan error, 1)
		ctx := withWaitBudget(t.Context(), &waitBudget{check: func(time.Duration, func() error) (func(), bool) {
			go func() { done <- client.waitRateLimit(next) }()
			synctest.Wait()
			return nil, false
		}})
		if err := client.waitRateLimit(ctx); err == nil {
			t.Fatal("expected first request to reject the wait")
		}
		if err := <-done; err != nil {
			t.Fatalf("rejected request consumed the next slot: %v", err)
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

	t.Run("short waiters before and during backoff leave the long waiter running", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c := NewClient(1000)
			if err := c.SetProxyURL("https://proxy.example"); err != nil {
				t.Fatal(err)
			}
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			transport := &backoffTransport{release: release}
			c.httpClient.Transport = transport
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			short, cancelShort := context.WithTimeout(ctx, 500*time.Millisecond)
			defer cancelShort()
			shortErr := make(chan error, 1)
			go func() {
				_, err := c.GetSeriesExtended(short, 81189)
				shortErr <- err
			}()
			synctest.Wait()
			longErr := make(chan error, 1)
			go func() {
				s, err := c.GetSeriesExtended(ctx, 81189)
				if err == nil && (s == nil || s.Name != "Breaking Bad") {
					err = errors.New("missing series after retry")
				}
				longErr <- err
			}()
			synctest.Wait()
			if transport.gets != 1 {
				t.Fatalf("got %d attempts, want one shared request", transport.gets)
			}

			unblock()
			synctest.Wait() // The long waiter is sleeping until Retry-After.
			if err := <-shortErr; err == nil || !strings.Contains(err.Error(), "would exceed caller deadline") || short.Err() != nil {
				t.Fatalf("short waiter err=%v, context=%v", err, short.Err())
			}
			if _, err := c.GetSeriesExtended(short, 81189); err == nil || !strings.Contains(err.Error(), "would exceed caller deadline") || short.Err() != nil {
				t.Fatalf("late waiter err=%v, context=%v", err, short.Err())
			}
			if err := <-longErr; err != nil {
				t.Fatal(err)
			}
			if transport.gets != 2 || c.seriesExtendedCache.len() != 1 {
				t.Fatalf("got %d attempts and %d entries, want 2 attempts and one cached success", transport.gets, c.seriesExtendedCache.len())
			}
		})
	})

	t.Run("coalesced rate-limiter wait fails fast when delay exceeds deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c := NewClient(1)
			transport := new(movieTransport)
			c.httpClient.Transport = transport
			if !c.limiter.Allow() {
				t.Fatal("expected initial limiter token")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer cancel()
			_, err := c.GetMovieExtended(ctx, 550)
			if err == nil || !strings.Contains(err.Error(), "would exceed context deadline") || ctx.Err() != nil {
				t.Fatalf("GetMovieExtended err=%v, context=%v, want immediate rate rejection", err, ctx.Err())
			}
			if transport.gets != 0 {
				t.Fatalf("GET attempts = %d, want 0", transport.gets)
			}
		})
	})
}

// paddedTransport answers each series and each of ten episode pages with an
// answer close to the size limit, and counts the requests.
type paddedTransport struct{ requests atomic.Int32 }

func (p *paddedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	p.requests.Add(1)
	padding := strings.Repeat("x", maxResponseBody-1024)
	body := `{"data":{"token":"token"}}`
	switch {
	case strings.HasSuffix(req.URL.Path, "/extended"):
		body = `{"data":{"id":1,"padding":"` + padding + `"}}`
	case strings.Contains(req.URL.Path, "/episodes/"):
		next := `"more"`
		if req.URL.Query().Get("page") == "9" {
			next = "null"
		}
		body = `{"data":{"episodes":[{"id":1,"seasonNumber":1,"padding":"` + padding + `"}]},"links":{"next":` + next + `}}`
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

// A scan of many series must not keep every record it saw, and an idle plugin
// must let go of them. A show's episode list still has to fit, however long, or
// it is fetched again for every season.
func TestSeriesCachesByteLimitAndIdleExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := NewClient(1000)
		transport := new(paddedTransport)
		client.httpClient.Transport = transport

		// Smaller limits keep the test quick: two records, one episode list.
		client.seriesExtendedCache.maxBytes /= seriesExtendedCacheMaxBytes / (2 * maxResponseBody)
		client.episodesCache.maxBytes /= 2

		for id := range 4 {
			if _, err := client.GetSeriesExtended(t.Context(), id+1); err != nil {
				t.Fatal(err)
			}
		}
		if got := client.seriesExtendedCache.len(); got != 2 {
			t.Errorf("series cache holds %d records, want 2", got)
		}

		for id := range 2 {
			before := transport.requests.Load()
			for range 3 { // seasons
				if _, err := client.getAllSeriesEpisodes(t.Context(), id+1, officialSeasonType, ""); err != nil {
					t.Fatal(err)
				}
			}
			if got := transport.requests.Load() - before; got != 10 {
				t.Errorf("a ten-page episode list took %d requests for three seasons, want 10", got)
			}
		}
		if got := client.episodesCache.len(); got != 1 {
			t.Errorf("episode cache holds %d lists of 20 MB, want 1", got)
		}

		time.Sleep(max(seriesExtendedCacheTTL, episodesCacheTTL))
		synctest.Wait()
		if series, episodes := client.seriesExtendedCache.len(), client.episodesCache.len(); series != 0 || episodes != 0 {
			t.Errorf("idle caches keep %d series and %d episode lists", series, episodes)
		}
	})
}
