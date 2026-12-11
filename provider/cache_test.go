package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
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
			w = c.waiters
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
				w = c.waiters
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
