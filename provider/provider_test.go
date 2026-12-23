package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Silo-Server/silo-plugin-tvdb/metadata"
)

func TestProviderSearchByTitleIncludesRemoteIDs(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"token": "test-token",
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/search":
			if r.URL.Query().Get("query") != "10 Tokyo Warriors" {
				t.Fatalf("query = %q, want 10 Tokyo Warriors", r.URL.Query().Get("query"))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": []map[string]any{{
					"name":             "倒凶十将伝",
					"aliases":          []string{"10 Tokyo Warriors"},
					"primary_language": "jpn",
					"year":             "1999",
					"tvdb_id":          "420105",
					"overview":         "Ten warriors defend Tokyo.",
					"remote_ids": []map[string]any{
						{"type": 12, "id": "201992", "sourceName": "TheMovieDB.com"},
						{"type": 2, "id": "tt18076310", "sourceName": "IMDB"},
					},
				}},
			})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()

	client := NewClient(1000)
	client.SetBaseURL(server.URL)
	p := NewProviderWithClient(client)

	results, err := p.Search(context.Background(), metadata.SearchQuery{
		Title:       "10 Tokyo Warriors",
		ContentType: "series",
		Language:    "en",
	})
	if err != nil {
		t.Fatalf("Search returned error: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("len(results) = %d, want 1", len(results))
	}
	ids := results[0].ProviderIDs
	if ids["tvdb"] != "420105" || ids["tmdb"] != "201992" || ids["imdb"] != "tt18076310" {
		t.Fatalf("provider ids = %+v, want tvdb/tmdb/imdb", ids)
	}
	if results[0].Name != "倒凶十将伝" || results[0].OriginalLanguage != "ja" || !results[0].TitleIsFallback {
		t.Fatalf("title metadata = (%q, %q, %v)", results[0].Name, results[0].OriginalLanguage, results[0].TitleIsFallback)
	}
	if len(results[0].TitleAliases) != 1 || results[0].TitleAliases[0].Title != "10 Tokyo Warriors" {
		t.Fatalf("aliases = %#v, want English search alias", results[0].TitleAliases)
	}
}

func TestGetSeriesMetadataIncludesSourceNameRemoteIDs(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data":   map[string]any{"token": "test-token"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/series/100/extended":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"id":       100,
					"name":     "Series",
					"overview": "Series overview",
					"remoteIds": []map[string]any{
						{"type": 0, "id": "201992", "sourceName": "TheMovieDB.com"},
						{"type": 0, "id": "tt18076310", "sourceName": "IMDb"},
					},
				},
			})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()

	client := NewClient(1000)
	client.SetBaseURL(server.URL)
	p := NewProviderWithClient(client)

	result, err := p.GetMetadata(context.Background(), metadata.MetadataRequest{
		ProviderIDs: map[string]string{"tvdb": "100"},
		ContentType: "series",
	})
	if err != nil {
		t.Fatalf("GetMetadata() error = %v", err)
	}
	if result.ProviderIDs["tvdb"] != "100" || result.ProviderIDs["tmdb"] != "201992" || result.ProviderIDs["imdb"] != "tt18076310" {
		t.Fatalf("provider ids = %+v, want tvdb/tmdb/imdb", result.ProviderIDs)
	}
}

func TestFillRemoteIDsUsesTypeAndSourceNameWithoutOverwrite(t *testing.T) {
	t.Parallel()

	ids := map[string]string{
		"imdb": "nm-existing",
		"tmdb": "existing-tmdb",
	}
	fillRemoteIDs(ids, []RemoteID{
		{Type: 0, ID: "tt-source", SourceName: "IMDb"},
		{Type: 0, ID: "source-tmdb", SourceName: "The Movie Database"},
		{Type: 2, ID: "tt-type", SourceName: ""},
		{Type: 12, ID: "type-tmdb", SourceName: ""},
	})

	if ids["imdb"] != "nm-existing" {
		t.Fatalf("imdb overwritten: got %q", ids["imdb"])
	}
	if ids["tmdb"] != "existing-tmdb" {
		t.Fatalf("tmdb overwritten: got %q", ids["tmdb"])
	}

	ids = map[string]string{}
	fillRemoteIDs(ids, []RemoteID{
		{Type: 0, ID: "30773-the-yogi-bear-show", SourceName: "TheMovieDB.com"},
		{Type: 0, ID: "not-an-imdb-id", SourceName: "imdb.com"},
		{Type: 0, ID: "tt123", SourceName: "imdb.com"},
		{Type: 0, ID: "nm1234567", SourceName: "imdb.com"},
		{Type: 0, ID: "201992", SourceName: "TheMovieDB.com"},
		{Type: 0, ID: "TT18076310", SourceName: "imdb.com"},
	})

	if ids["tmdb"] != "201992" || ids["imdb"] != "tt18076310" {
		t.Fatalf("provider ids = %+v, want source-name tmdb/imdb", ids)
	}
}

// artworkFixture builds a TVDB artwork JSON object for image test responses.
// A nil includesText leaves the key out entirely, matching a provider that
// does not report text presence; extra merges in optional keys such as
// "thumbnail" or "language".
func artworkFixture(id, artType int, url string, width, height, score int, includesText any, extra map[string]any) map[string]any {
	artwork := map[string]any{
		"id":     id,
		"type":   artType,
		"image":  url,
		"width":  width,
		"height": height,
		"score":  score,
	}
	if includesText != nil {
		artwork["includesText"] = includesText
	}
	for key, value := range extra {
		artwork[key] = value
	}
	return artwork
}

func TestGetImagesReturnsArtworkImageURLs(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"token": "test-token",
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/series/99/extended":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"id":   99,
					"name": "Series",
					"artworks": []map[string]any{
						artworkFixture(1, 2, "https://artworks.example/poster-original.jpg", 2000, 3000, 10, true, map[string]any{
							"thumbnail": "https://artworks.example/poster-thumb.jpg",
						}),
						artworkFixture(2, 3, "https://artworks.example/background-original.jpg", 3840, 2160, 8, false, map[string]any{
							"thumbnail": "",
						}),
						artworkFixture(3, 23, "https://artworks.example/logo-original.png", 800, 310, 7, nil, nil),
						artworkFixture(4, 22, "https://artworks.example/clearart-original.png", 1000, 562, 9, nil, nil),
					},
				},
			})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()

	client := NewClient(1000)
	client.SetBaseURL(server.URL)
	p := NewProviderWithClient(client)

	images, err := p.GetImages(context.Background(), metadata.ImageRequest{
		ProviderIDs: map[string]string{"tvdb": "99"},
		ContentType: "series",
	})
	if err != nil {
		t.Fatalf("GetImages() error = %v", err)
	}
	if len(images) != 3 {
		t.Fatalf("len(images) = %d, want 3", len(images))
	}

	got := map[metadata.ImageType]metadata.RemoteImage{}
	for _, img := range images {
		got[img.Type] = img
	}

	if got[metadata.ImagePoster].URL != "https://artworks.example/poster-original.jpg" {
		t.Fatalf("poster URL = %q", got[metadata.ImagePoster].URL)
	}
	if got[metadata.ImagePoster].IncludesText == nil || !*got[metadata.ImagePoster].IncludesText {
		t.Fatalf("poster IncludesText = %v, want true", got[metadata.ImagePoster].IncludesText)
	}
	if got[metadata.ImageBackdrop].URL != "https://artworks.example/background-original.jpg" {
		t.Fatalf("backdrop URL = %q", got[metadata.ImageBackdrop].URL)
	}
	if got[metadata.ImageBackdrop].IncludesText == nil || *got[metadata.ImageBackdrop].IncludesText {
		t.Fatalf("backdrop IncludesText = %v, want false", got[metadata.ImageBackdrop].IncludesText)
	}
	if got[metadata.ImageLogo].URL != "https://artworks.example/logo-original.png" {
		t.Fatalf("logo URL = %q", got[metadata.ImageLogo].URL)
	}
	if got[metadata.ImageLogo].IncludesText != nil {
		t.Fatalf("logo IncludesText = %v, want nil for an omitted provider value", got[metadata.ImageLogo].IncludesText)
	}
}

func TestMovieMetadataRequiresTitleAfterTranslation(t *testing.T) {
	client := NewClient(100)
	client.httpClient.Transport = &movieTransport{firstReply: `{"status":"success","data":{"id":42,"image":"poster.jpg"}}`}
	p := NewProviderWithClient(client)
	ids := map[string]string{"tvdb": "42"}
	req := metadata.MetadataRequest{ContentType: "movie", ProviderIDs: ids}
	if got, err := p.GetMetadata(t.Context(), req); err == nil || got != nil {
		t.Fatalf("poster alone yielded metadata %+v, error %v", got, err)
	}
	client = NewClient(100)
	client.httpClient.Transport = &movieTransport{firstReply: `{"status":"success","data":{"id":42,"originalLanguage":"eng",
		"translations":{"nameTranslations":[{"language":"eng","name":"Translated"}],"overviewTranslations":[{"language":"eng","overview":"Plot"}]}}}`}
	req.Language = "en"
	got, err := NewProviderWithClient(client).GetMetadata(t.Context(), req)
	if err != nil || got == nil || !got.HasMetadata || got.Title != "Translated" {
		t.Fatalf("expected translated movie title, got %+v, %v", got, err)
	}
}

func TestMovieArtworkDoesNotHideRecoveredTitle(t *testing.T) {
	client := NewClient(100)
	client.httpClient.Transport = &movieTransport{firstReply: `{"status":"success","data":{"id":42,"image":"poster.jpg"}}`}
	p := NewProviderWithClient(client)
	ids := map[string]string{"tvdb": "42"}
	images, err := p.GetImages(t.Context(), metadata.ImageRequest{ContentType: "movie", ProviderIDs: ids})
	if err != nil || len(images) != 1 || images[0].URL != "poster.jpg" {
		t.Fatalf("missing movie artwork: %+v, %v", images, err)
	}
	got, err := p.GetMetadata(t.Context(), metadata.MetadataRequest{ContentType: "movie", ProviderIDs: ids})
	if err != nil || got == nil || got.Title != "Recovered" {
		t.Fatalf("movie after poster lookup: %+v, %v", got, err)
	}
}

func TestMovieMetadataRecoversTitleFromEndpoint(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			_, _ = w.Write([]byte(`{"status":"success","data":{"token":"test"}}`))
		case "/movies/42/extended":
			switch calls.Add(1) {
			case 1:
				_, _ = w.Write([]byte(`{"status":"success","data":{"id":42}}`))
			case 2:
				_, _ = w.Write([]byte(`{"status":"success","data":{"id":42,"originalLanguage":"fra",
					"translations":{"nameTranslations":[{"language":"fra","name":"  "}],"overviewTranslations":[{"language":"fra","overview":"Résumé"}]}}}`))
			default:
				_, _ = w.Write([]byte(`{"status":"success","data":{"id":42,"name":"Recovered"}}`))
			}
		case "/movies/42/translations/fra":
			_, _ = w.Write([]byte(`{"status":"success","data":{"language":"fra","name":"Traduction"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := NewClient(100)
	client.SetBaseURL(server.URL)
	p := NewProviderWithClient(client)
	req := metadata.MetadataRequest{ContentType: "movie", ProviderIDs: map[string]string{"tvdb": "42"}, Language: "fr"}
	for _, why := range []string{"missing title", "whitespace title with overview"} {
		got, err := p.GetMetadata(t.Context(), req)
		if err != nil || got == nil || got.Title != "Traduction" || got.TitleLanguage != "fr" {
			t.Fatalf("movie from translation endpoint (%s) = %+v, %v", why, got, err)
		}
	}
	req.Language = ""
	got, err := p.GetMetadata(t.Context(), req)
	if err != nil || got == nil || got.Title != "Recovered" || calls.Load() != 3 {
		t.Fatalf("lookup reused an incomplete movie: %+v, %v", got, err)
	}
}

func TestMovieMetadataUsesEmbeddedTitleWithoutLanguage(t *testing.T) {
	client := NewClient(100)
	client.httpClient.Transport = &movieTransport{firstReply: `{"status":"success","data":{"id":42,"originalLanguage":"jpn",
		"translations":{"nameTranslations":[{"language":"jpn","name":"Alias","isAlias":true},
			{"language":"eng","name":"Alternate"},{"language":"fra","name":"Titre","isPrimary":true}]}}}`}
	p := NewProviderWithClient(client)
	req := metadata.MetadataRequest{ContentType: "movie", ProviderIDs: map[string]string{"tvdb": "42"}}
	got, err := p.GetMetadata(t.Context(), req)
	if err != nil || got == nil || got.Title != "Titre" || got.TitleLanguage != "fr" {
		t.Fatalf("movie without a preferred language = %+v, %v", got, err)
	}
}

func TestGetImagesUsesMovieClearLogoNotClearArt(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data":   map[string]any{"token": "test-token"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/movies/77/extended":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"id":   77,
					"name": "Movie",
					"artworks": []map[string]any{
						artworkFixture(1, 25, "https://artworks.example/movie-logo.png", 800, 310, 5, nil, nil),
						artworkFixture(2, 24, "https://artworks.example/movie-clearart.png", 1000, 562, 9, nil, nil),
					},
				},
			})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()

	client := NewClient(1000)
	client.SetBaseURL(server.URL)

	images, err := NewProviderWithClient(client).GetImages(context.Background(), metadata.ImageRequest{
		ProviderIDs: map[string]string{"tvdb": "77"},
		ContentType: "movie",
	})
	if err != nil {
		t.Fatalf("GetImages() error = %v", err)
	}
	if len(images) != 1 {
		t.Fatalf("len(images) = %d, want 1: %+v", len(images), images)
	}
	if images[0].Type != metadata.ImageLogo || images[0].URL != "https://artworks.example/movie-logo.png" {
		t.Fatalf("image = %+v, want movie ClearLogo", images[0])
	}
}

func TestGetImagesReturnsExactSeasonGallery(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data":   map[string]any{"token": "test-token"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/series/99/extended":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"id": 99,
					"artworks": []map[string]any{{
						"type": 2, "image": "https://artworks.example/show-poster.jpg",
					}},
					"seasons": []map[string]any{
						{"id": 700, "number": 0, "type": map[string]any{"id": 1, "name": "Official"}},
						{"id": 699, "number": 0, "type": map[string]any{"id": 1, "name": "Official"}},
						{"id": 701, "number": 1, "type": map[string]any{"id": 1, "name": "Official"}},
						{"id": 799, "number": 0, "type": map[string]any{"id": 2, "name": "DVD"}},
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/seasons/699/extended":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"id":     699,
					"number": 0,
					"image":  "https://artworks.example/specials-primary.jpg",
					"artwork": []map[string]any{
						{"id": 1, "type": 7, "image": "https://artworks.example/specials-one.jpg", "language": "eng", "score": 9, "width": 2000, "height": 3000},
						{"id": 2, "type": 14, "image": "https://artworks.example/specials-two.jpg", "language": "fra", "score": 8, "width": 2000, "height": 3000},
						{"id": 3, "type": 7, "image": "https://artworks.example/specials-landscape.jpg", "score": 10, "width": 3840, "height": 2160},
						{"id": 4, "type": 7, "image": "https://artworks.example/specials-unknown-size.jpg", "score": 10, "width": 0, "height": 0},
					},
				},
			})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()

	client := NewClient(1000)
	client.SetBaseURL(server.URL)
	specials := 0
	images, err := NewProviderWithClient(client).GetImages(context.Background(), metadata.ImageRequest{
		ProviderIDs:  map[string]string{"tvdb": "99"},
		ContentType:  "series",
		SeasonNumber: &specials,
	})
	if err != nil {
		t.Fatalf("GetImages() error = %v", err)
	}
	if len(images) != 3 {
		t.Fatalf("images = %#v, want two season artworks plus primary", images)
	}
	gotURLs := make(map[string]bool, len(images))
	for _, image := range images {
		gotURLs[image.URL] = true
		if image.Type != metadata.ImagePoster {
			t.Fatalf("image type = %v, want season poster", image.Type)
		}
		if image.SeasonNumber == nil || *image.SeasonNumber != 0 {
			t.Fatalf("image SeasonNumber = %v, want present Specials value 0", image.SeasonNumber)
		}
		if strings.Contains(image.URL, "show-poster") {
			t.Fatalf("show poster leaked into exact season gallery: %#v", image)
		}
		if image.URL == "https://artworks.example/specials-primary.jpg" && image.Rating != 0 {
			t.Fatalf("primary fallback rating = %v, want unknown score 0", image.Rating)
		}
	}
	for _, want := range []string{
		"https://artworks.example/specials-one.jpg",
		"https://artworks.example/specials-unknown-size.jpg",
		"https://artworks.example/specials-primary.jpg",
	} {
		if !gotURLs[want] {
			t.Errorf("season gallery missing %q: %#v", want, images)
		}
	}
	for _, rejected := range []string{
		"https://artworks.example/specials-two.jpg",
		"https://artworks.example/specials-landscape.jpg",
	} {
		if gotURLs[rejected] {
			t.Errorf("season gallery included rejected artwork %q: %#v", rejected, images)
		}
	}
}

func TestGetImagesDoesNotAppendFilteredSeasonPrimary(t *testing.T) {
	t.Parallel()

	const filteredPrimary = "https://artworks.example/not-a-season-poster.jpg"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success", "data": map[string]any{"token": "test-token"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/series/99/extended":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"id": 99,
					"seasons": []map[string]any{
						{"id": 701, "number": 1, "type": map[string]any{"id": 1}},
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/seasons/701/extended":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"id": 701, "number": 1, "image": filteredPrimary,
					"artwork": []map[string]any{
						{"id": 1, "type": 14, "image": filteredPrimary, "width": 2000, "height": 3000},
						{"id": 2, "type": 7, "image": "https://artworks.example/accepted.jpg", "width": 2000, "height": 3000},
					},
				},
			})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()

	client := NewClient(1000)
	client.SetBaseURL(server.URL)
	seasonNumber := 1
	images, err := NewProviderWithClient(client).GetImages(context.Background(), metadata.ImageRequest{
		ProviderIDs: map[string]string{"tvdb": "99"}, ContentType: "series", SeasonNumber: &seasonNumber,
	})
	if err != nil {
		t.Fatalf("GetImages() error = %v", err)
	}
	if len(images) != 1 || images[0].URL != "https://artworks.example/accepted.jpg" {
		t.Fatalf("images = %#v, want only the accepted season poster", images)
	}
}

func TestSeriesExtendedCacheSharedBySeasonsAndGallery(t *testing.T) {
	t.Parallel()

	var seriesCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success", "data": map[string]any{"token": "test-token"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/series/99/extended":
			seriesCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"id": 99,
					"seasons": []map[string]any{
						{"id": 701, "number": 1, "image": "https://artworks.example/season.jpg", "type": map[string]any{"id": 1}},
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/seasons/701/extended":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"id": 701, "number": 1, "image": "https://artworks.example/season.jpg",
				},
			})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()

	client := NewClient(1000)
	client.SetBaseURL(server.URL)
	provider := NewProviderWithClient(client)
	seasons, err := provider.GetSeasons(context.Background(), metadata.SeasonsRequest{
		ProviderIDs: map[string]string{"tvdb": "99"},
	})
	if err != nil {
		t.Fatalf("GetSeasons() error = %v", err)
	}
	if len(seasons) != 1 {
		t.Fatalf("seasons = %#v, want one official season", seasons)
	}

	seasonNumber := 1
	images, err := provider.GetImages(context.Background(), metadata.ImageRequest{
		ProviderIDs: map[string]string{"tvdb": "99"}, ContentType: "series", SeasonNumber: &seasonNumber,
	})
	if err != nil {
		t.Fatalf("GetImages() error = %v", err)
	}
	if len(images) != 1 || images[0].URL != "https://artworks.example/season.jpg" || images[0].Rating != 0 {
		t.Fatalf("images = %#v, want the zero-rated canonical season poster", images)
	}
	if got := seriesCalls.Load(); got != 1 {
		t.Fatalf("series extended calls = %d, want 1 shared by seasons and gallery", got)
	}
}

func TestGetSeasonsPicksPosterInRequestedLanguage(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success", "data": map[string]any{"token": "test-token"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/series/99/extended":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"id": 99, "originalLanguage": "eng",
					"seasons": []map[string]any{
						{"id": 701, "number": 1, "image": "https://artworks.example/s1-hun.jpg", "type": map[string]any{"id": 1}},
						{"id": 702, "number": 2, "image": "https://artworks.example/s2-primary.jpg", "type": map[string]any{"id": 1}},
						{"id": 703, "number": 3, "image": "https://artworks.example/s3.jpg", "type": map[string]any{"id": 1}},
					},
					"artworks": []map[string]any{
						{"id": 1, "type": 7, "seasonId": 701, "image": "https://artworks.example/s1-hun.jpg", "language": "hun", "score": 1, "includesText": true, "width": 400, "height": 578},
						{"id": 2, "type": 7, "seasonId": 701, "image": "https://artworks.example/s1-eng-low.jpg", "language": "eng", "score": 5, "width": 400, "height": 578},
						{"id": 3, "type": 7, "seasonId": 701, "image": "https://artworks.example/s1-eng.jpg", "language": "eng", "score": 100000, "includesText": true, "width": 400, "height": 578},
						{"id": 4, "type": 7, "seasonId": 702, "image": "https://artworks.example/s2-primary.jpg", "language": "eng", "score": 10, "width": 400, "height": 578},
						{"id": 5, "type": 7, "seasonId": 702, "image": "https://artworks.example/s2-eng.jpg", "language": "eng", "score": 100000, "width": 400, "height": 578},
						{"id": 7, "type": 6, "seasonId": 703, "image": "https://artworks.example/s3-banner.jpg", "language": "eng", "score": 100000, "width": 758, "height": 140},
						{"id": 6, "type": 2, "image": "https://artworks.example/series-poster.jpg", "language": "eng", "score": 100000, "width": 680, "height": 1000},
					},
				},
			})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()

	client := NewClient(1000)
	client.SetBaseURL(server.URL)
	seasons, err := NewProviderWithClient(client).GetSeasons(context.Background(), metadata.SeasonsRequest{
		ProviderIDs: map[string]string{"tvdb": "99"}, Language: "en",
	})
	if err != nil {
		t.Fatalf("GetSeasons() error = %v", err)
	}

	want := map[int]string{
		1: "https://artworks.example/s1-eng.jpg",
		2: "https://artworks.example/s2-primary.jpg",
		3: "https://artworks.example/s3.jpg",
	}
	if len(seasons) != len(want) {
		t.Fatalf("seasons = %#v, want %d seasons", seasons, len(want))
	}
	for _, season := range seasons {
		if season.PosterPath != want[season.SeasonNumber] {
			t.Errorf("season %d poster = %q, want %q", season.SeasonNumber, season.PosterPath, want[season.SeasonNumber])
		}
	}
}

func TestSeasonPosterPath(t *testing.T) {
	t.Parallel()

	textless, hasText := false, true
	poster := func(url, language string, score int) ArtworkRecord {
		return ArtworkRecord{Type: seasonPosterArtworkTypeID, Image: url, Language: language, Score: score, Width: 400, Height: 578}
	}
	textlessPoster := func(url, language string, score int) ArtworkRecord {
		artwork := poster(url, language, score)
		artwork.IncludesText = &textless
		return artwork
	}
	landscape := poster("wide", "eng", 100000)
	landscape.Width, landscape.Height = 1000, 562

	tests := []struct {
		name     string
		artworks []ArtworkRecord
		primary  string
		language string
		want     string
	}{
		{
			name:     "requested language beats English",
			artworks: []ArtworkRecord{poster("en", "eng", 100000), poster("de", "deu", 0)},
			primary:  "en",
			language: "de-DE",
			want:     "de",
		},
		{
			name:     "English is the fallback language",
			artworks: []ArtworkRecord{poster("hu", "hun", 100000), poster("en", "eng", 0)},
			primary:  "hu",
			language: "fr",
			want:     "en",
		},
		{
			name:     "no requested language prefers English",
			artworks: []ArtworkRecord{poster("ru", "rus", 100000), poster("en", "eng", 0)},
			primary:  "ru",
			want:     "en",
		},
		{
			name:     "primary wins within its tier",
			artworks: []ArtworkRecord{poster("en-top", "eng", 100000), poster("en-primary", "eng", 1)},
			primary:  "en-primary",
			language: "en",
			want:     "en-primary",
		},
		{
			name:     "highest score wins within a tier",
			artworks: []ArtworkRecord{poster("de-low", "deu", 1), poster("de-high", "deu", 9), poster("de-mid", "deu", 5)},
			language: "de",
			want:     "de-high",
		},
		{
			name:     "equal scores keep API order",
			artworks: []ArtworkRecord{poster("first", "eng", 7), poster("second", "eng", 7)},
			language: "en",
			want:     "first",
		},
		{
			name:     "other text beats textless art",
			artworks: []ArtworkRecord{textlessPoster("clean", "eng", 100000), poster("ja", "jpn", 0)},
			primary:  "clean",
			language: "en",
			want:     "ja",
		},
		{
			name:     "untagged art is textless",
			artworks: []ArtworkRecord{poster("untagged", "", 100000), poster("es", "spa", 0)},
			language: "en",
			want:     "es",
		},
		{
			name:     "textless art is used when nothing has text",
			artworks: []ArtworkRecord{textlessPoster("clean-low", "", 1), textlessPoster("clean-high", "", 2)},
			language: "en",
			want:     "clean-high",
		},
		{
			name:     "requested language as a three-letter code",
			artworks: []ArtworkRecord{poster("en", "eng", 100000), poster("de", "deu", 0)},
			language: "deu",
			want:     "de",
		},
		{
			name: "text flag without a language ranks as other text",
			artworks: []ArtworkRecord{
				textlessPoster("clean", "eng", 100000),
				{Type: seasonPosterArtworkTypeID, Image: "untagged-text", Score: 1, IncludesText: &hasText},
			},
			language: "en",
			want:     "untagged-text",
		},
		{
			name:     "any season poster beats an unlisted primary",
			artworks: []ArtworkRecord{poster("de", "deu", 0)},
			primary:  "unlisted",
			language: "en",
			want:     "de",
		},
		{
			name:    "unlisted primary is kept when the season has no poster",
			primary: "unlisted",
			want:    "unlisted",
		},
		{
			name:     "landscape art is skipped",
			artworks: []ArtworkRecord{landscape, poster("de", "deu", 0)},
			primary:  "wide",
			language: "en",
			want:     "de",
		},
		{
			name: "banner primary is skipped",
			artworks: []ArtworkRecord{
				{Type: 6, Image: "banner", Language: "eng", Score: 100000, Width: 758, Height: 140},
				poster("de", "deu", 0),
			},
			primary:  "banner",
			language: "en",
			want:     "de",
		},
		{
			name: "banner primary is not used as a poster",
			artworks: []ArtworkRecord{
				{Type: 6, Image: "banner", Language: "eng", Score: 100000, Width: 758, Height: 140},
			},
			primary:  "banner",
			language: "en",
			want:     "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := seasonPosterPath(tt.artworks, tt.primary, tt.language); got != tt.want {
				t.Fatalf("seasonPosterPath() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestEnsurePrimaryImagePreservesProviderScores(t *testing.T) {
	t.Parallel()

	images := []metadata.RemoteImage{
		{URL: "https://artworks.example/primary.jpg", Type: metadata.ImagePoster, Rating: 7},
		{URL: "https://artworks.example/top-voted.jpg", Type: metadata.ImagePoster, Rating: 9},
	}
	got := ensurePrimaryImage(images, metadata.ImagePoster, "https://artworks.example/primary.jpg", "", false)
	if len(got) != 2 {
		t.Fatalf("images = %#v, want no duplicate primary", got)
	}
	if got[0].Rating != 7 || got[1].Rating != 9 {
		t.Fatalf("ratings = [%v, %v], want provider scores [7, 9]", got[0].Rating, got[1].Rating)
	}

	got = ensurePrimaryImage(got, metadata.ImagePoster, "https://artworks.example/missing-primary.jpg", "", false)
	if len(got) != 3 || got[2].Rating != 0 {
		t.Fatalf("missing primary = %#v, want appended poster with unknown score 0", got)
	}
}

func TestGetImagesPrefersTVDBPrimaryPoster(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"token": "test-token",
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/series/99/extended":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"id":    99,
					"name":  "Series",
					"image": "https://artworks.example/poster-primary.jpg",
					"artworks": []map[string]any{
						artworkFixture(1, 2, "https://artworks.example/poster-primary.jpg", 2000, 3000, 10, true, map[string]any{
							"language": "eng",
						}),
						artworkFixture(2, 2, "https://artworks.example/poster-textless.jpg", 2000, 3000, 11, false, map[string]any{
							"language": "",
						}),
					},
				},
			})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()

	client := NewClient(1000)
	client.SetBaseURL(server.URL)
	p := NewProviderWithClient(client)

	images, err := p.GetImages(context.Background(), metadata.ImageRequest{
		ProviderIDs: map[string]string{"tvdb": "99"},
		ContentType: "series",
	})
	if err != nil {
		t.Fatalf("GetImages() error = %v", err)
	}

	var primary, textless *metadata.RemoteImage
	for i := range images {
		switch images[i].URL {
		case "https://artworks.example/poster-primary.jpg":
			primary = &images[i]
		case "https://artworks.example/poster-textless.jpg":
			textless = &images[i]
		}
	}

	if primary == nil {
		t.Fatal("primary poster missing from GetImages() result")
	}
	if textless == nil {
		t.Fatal("alternate poster missing from GetImages() result")
	}
	if primary.Language != "en" {
		t.Fatalf("primary language = %q, want en", primary.Language)
	}
	if primary.IncludesText == nil || !*primary.IncludesText {
		t.Fatalf("primary IncludesText = %v, want true", primary.IncludesText)
	}
	if textless.IncludesText == nil || *textless.IncludesText {
		t.Fatalf("textless IncludesText = %v, want false", textless.IncludesText)
	}
	if primary.Rating <= textless.Rating {
		t.Fatalf("primary rating = %v, textless rating = %v; want primary > textless", primary.Rating, textless.Rating)
	}
}

func TestGetImagesAddsPrimaryPosterWhenArtworkListMissesIt(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"token": "test-token",
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/series/99/extended":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"id":    99,
					"name":  "Series",
					"image": "https://artworks.example/poster-primary.jpg",
					"artworks": []map[string]any{
						artworkFixture(2, 2, "https://artworks.example/poster-alt.jpg", 2000, 3000, 11, nil, map[string]any{
							"language": "",
						}),
					},
				},
			})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()

	client := NewClient(1000)
	client.SetBaseURL(server.URL)
	p := NewProviderWithClient(client)

	images, err := p.GetImages(context.Background(), metadata.ImageRequest{
		ProviderIDs: map[string]string{"tvdb": "99"},
		ContentType: "series",
	})
	if err != nil {
		t.Fatalf("GetImages() error = %v", err)
	}

	var primary, alt *metadata.RemoteImage
	for i := range images {
		switch images[i].URL {
		case "https://artworks.example/poster-primary.jpg":
			primary = &images[i]
		case "https://artworks.example/poster-alt.jpg":
			alt = &images[i]
		}
	}

	if primary == nil {
		t.Fatal("primary poster was not appended to GetImages() result")
	}
	if alt == nil {
		t.Fatal("alternate poster missing from GetImages() result")
	}
	if primary.Rating <= alt.Rating {
		t.Fatalf("primary rating = %v, alt rating = %v; want primary > alt", primary.Rating, alt.Rating)
	}
}

// ---------------------------------------------------------------------------
// Translation tests
// ---------------------------------------------------------------------------

// newTranslationTestServer creates a test server that serves a Japanese series
// with embedded translations and per-entity translation endpoints.
func newTranslationTestServer(t *testing.T, translationCalls *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data":   map[string]any{"token": "test-token"},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/series/100/extended":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"id":               100,
					"name":             "Original Japanese Title",
					"overview":         "Original Japanese overview",
					"originalLanguage": "jpn",
					"image":            "https://example.com/poster.jpg",
					"translations": map[string]any{
						"nameTranslations": []map[string]any{
							{"language": "jpn", "name": "Original Japanese Title"},
							{"language": "eng", "name": "English Series Title"},
							{"language": "eng", "name": "An Alias", "isAlias": true},
							{"language": "por", "name": "Título"},
							{"language": "pt", "name": "Título"},
							{"language": "zhtw", "name": "標題"},
						},
						"overviewTranslations": []map[string]any{
							{"language": "jpn", "overview": "Original Japanese overview"},
							{"language": "eng", "overview": "English series overview"},
						},
					},
					"seasons": []map[string]any{
						{"id": 200, "seriesId": 100, "number": 1, "type": map[string]any{"id": 1, "name": "Aired Order"}},
					},
				},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/series/100/translations/eng":
			if translationCalls != nil {
				translationCalls.Add(1)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"name":     "English Series Title",
					"overview": "English series overview",
					"language": "eng",
				},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/series/100/episodes/official":
			// Bulk base (original-language) episode list for the whole series.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"series": map[string]any{"id": 100, "originalLanguage": "jpn"},
					"episodes": []map[string]any{
						{"id": 301, "name": "Japanese Ep 1", "overview": "JP overview 1", "number": 1, "seasonNumber": 1},
						{"id": 302, "name": "Japanese Ep 2", "overview": "JP overview 2", "number": 2, "seasonNumber": 1},
						{"id": 303, "name": "Japanese Ep 3", "overview": "JP overview 3", "number": 3, "seasonNumber": 1},
					},
				},
				"links": map[string]any{"next": nil},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/series/100/episodes/official/eng":
			// Bulk translated episode list — one call for the whole series.
			if translationCalls != nil {
				translationCalls.Add(1)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"series": map[string]any{"id": 100, "originalLanguage": "jpn"},
					"episodes": []map[string]any{
						{"id": 301, "name": "English Ep 1", "overview": "EN overview 1", "number": 1, "seasonNumber": 1},
						{"id": 302, "name": "English Ep 2", "overview": "EN overview 2", "number": 2, "seasonNumber": 1},
						{"id": 303, "name": "English Ep 3", "overview": "EN overview 3", "number": 3, "seasonNumber": 1},
					},
				},
				"links": map[string]any{"next": nil},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/seasons/200/extended":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"id":       200,
					"seriesId": 100,
					"number":   1,
					"type":     map[string]any{"id": 1, "name": "Aired Order"},
					"episodes": []map[string]any{
						{"id": 301, "name": "Japanese Ep 1", "overview": "JP overview 1", "number": 1, "seasonNumber": 1},
						{"id": 302, "name": "Japanese Ep 2", "overview": "JP overview 2", "number": 2, "seasonNumber": 1},
						{"id": 303, "name": "Japanese Ep 3", "overview": "JP overview 3", "number": 3, "seasonNumber": 1},
					},
				},
			})

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/episodes/") && strings.HasSuffix(r.URL.Path, "/translations/eng"):
			if translationCalls != nil {
				translationCalls.Add(1)
			}
			// Extract episode ID from path.
			parts := strings.Split(r.URL.Path, "/")
			epID := parts[2]
			names := map[string]string{"301": "English Ep 1", "302": "English Ep 2", "303": "English Ep 3"}
			overviews := map[string]string{"301": "EN overview 1", "302": "EN overview 2", "303": "EN overview 3"}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"name":     names[epID],
					"overview": overviews[epID],
					"language": "eng",
				},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/seasons/200/translations/eng":
			if translationCalls != nil {
				translationCalls.Add(1)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"name":     "Season 1",
					"overview": "English season overview",
					"language": "eng",
				},
			})

		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
		}
	}))
}

func TestGetSeriesMetadata_TranslatesNonNativeLanguage(t *testing.T) {
	t.Parallel()

	server := newTranslationTestServer(t, nil)
	defer server.Close()

	client := NewClient(1000)
	client.SetBaseURL(server.URL)
	p := NewProviderWithClient(client)

	result, err := p.GetMetadata(context.Background(), metadata.MetadataRequest{
		ProviderIDs: map[string]string{"tvdb": "100"},
		ContentType: "series",
		Language:    "en",
	})
	if err != nil {
		t.Fatalf("GetMetadata() error = %v", err)
	}
	if result.Title != "English Series Title" {
		t.Fatalf("Title = %q, want %q", result.Title, "English Series Title")
	}
	if result.Overview != "English series overview" {
		t.Fatalf("Overview = %q, want %q", result.Overview, "English series overview")
	}
	if result.OverviewLanguage != "" {
		t.Fatalf("OverviewLanguage = %q, want empty for a translated overview", result.OverviewLanguage)
	}
	if result.TitleLanguage != "en" || result.TitleIsFallback || result.OriginalLanguage != "ja" || result.OriginalTitle != "Original Japanese Title" {
		t.Fatalf("title language metadata = title:%q fallback:%v original_language:%q original_title:%q", result.TitleLanguage, result.TitleIsFallback, result.OriginalLanguage, result.OriginalTitle)
	}
	if !result.TitleAliasesComplete {
		t.Fatal("full TVDB extended response must mark title aliases complete")
	}
	foundOriginal, foundEnglish := false, false
	for _, alias := range result.TitleAliases {
		foundOriginal = foundOriginal || alias.Title == "Original Japanese Title" && alias.Language == "ja" && alias.Kind == "original"
		foundEnglish = foundEnglish || alias.Title == "English Series Title" && alias.Language == "en" && alias.Kind == "localized"
	}
	if !foundOriginal || !foundEnglish {
		t.Fatalf("title aliases = %#v, want Japanese original and English localized aliases", result.TitleAliases)
	}
	// Portugal's and Brazil's titles stay apart even when they match.
	want := []metadata.LocalizedTitle{
		{Title: "Original Japanese Title", Language: "ja"}, {Title: "English Series Title", Language: "en"},
		{Title: "Título", Language: "pt-PT"}, {Title: "Título", Language: "pt-BR"}, {Title: "標題", Language: "zh-Hant"},
	}
	if !slices.Equal(result.LocalizedTitles, want) {
		t.Fatalf("localized titles = %#v, want %#v", result.LocalizedTitles, want)
	}
}

func TestGetSeriesMetadata_SkipsTranslationWhenLanguageMatchesOriginal(t *testing.T) {
	t.Parallel()

	var translationCalls atomic.Int32
	server := newTranslationTestServer(t, &translationCalls)
	defer server.Close()

	client := NewClient(1000)
	client.SetBaseURL(server.URL)
	p := NewProviderWithClient(client)

	result, err := p.GetMetadata(context.Background(), metadata.MetadataRequest{
		ProviderIDs: map[string]string{"tvdb": "100"},
		ContentType: "series",
		Language:    "ja", // matches originalLanguage "jpn"
	})
	if err != nil {
		t.Fatalf("GetMetadata() error = %v", err)
	}
	// Should use original data without fetching translations.
	if result.Title != "Original Japanese Title" {
		t.Fatalf("Title = %q, want %q", result.Title, "Original Japanese Title")
	}
	if result.TitleLanguage != "ja" || result.TitleIsFallback || result.OriginalLanguage != "ja" {
		t.Fatalf("native title metadata = (%q, %v, %q)", result.TitleLanguage, result.TitleIsFallback, result.OriginalLanguage)
	}
	if translationCalls.Load() != 0 {
		t.Fatalf("translation endpoint called %d times, want 0", translationCalls.Load())
	}
}

func TestGetSeriesMetadata_UsesEmbeddedTranslationsWithoutDedicatedEndpoint(t *testing.T) {
	t.Parallel()

	var translationCalls atomic.Int32
	server := newTranslationTestServer(t, &translationCalls)
	defer server.Close()

	client := NewClient(1000)
	client.SetBaseURL(server.URL)
	p := NewProviderWithClient(client)

	result, err := p.GetMetadata(context.Background(), metadata.MetadataRequest{
		ProviderIDs: map[string]string{"tvdb": "100"},
		ContentType: "series",
		Language:    "en",
	})
	if err != nil {
		t.Fatalf("GetMetadata() error = %v", err)
	}
	// Should get English data from embedded translations.
	if result.Title != "English Series Title" {
		t.Fatalf("Title = %q, want %q", result.Title, "English Series Title")
	}
	if result.Overview != "English series overview" {
		t.Fatalf("Overview = %q, want %q", result.Overview, "English series overview")
	}
	// Should NOT call the dedicated translation endpoint since embedded data was sufficient.
	if translationCalls.Load() != 0 {
		t.Fatalf("dedicated translation endpoint called %d times, want 0 (embedded was sufficient)", translationCalls.Load())
	}
}

func TestGetEpisodes_TranslatesViaBulkEndpoint(t *testing.T) {
	t.Parallel()

	var translationCalls atomic.Int32
	server := newTranslationTestServer(t, &translationCalls)
	defer server.Close()

	client := NewClient(1000)
	client.SetBaseURL(server.URL)
	p := NewProviderWithClient(client)

	episodes, err := p.GetEpisodes(context.Background(), metadata.EpisodesRequest{
		ProviderIDs:  map[string]string{"tvdb": "100"},
		SeasonNumber: 1,
		Language:     "en",
	})
	if err != nil {
		t.Fatalf("GetEpisodes() error = %v", err)
	}
	if len(episodes) != 3 {
		t.Fatalf("len(episodes) = %d, want 3", len(episodes))
	}

	// Verify all episodes were translated.
	for i, ep := range episodes {
		wantTitle := []string{"English Ep 1", "English Ep 2", "English Ep 3"}[i]
		wantOverview := []string{"EN overview 1", "EN overview 2", "EN overview 3"}[i]
		if ep.Title != wantTitle {
			t.Errorf("episodes[%d].Title = %q, want %q", i, ep.Title, wantTitle)
		}
		if ep.Overview != wantOverview {
			t.Errorf("episodes[%d].Overview = %q, want %q", i, ep.Overview, wantOverview)
		}
	}

	// The bulk translated endpoint must be hit exactly once for the whole
	// season — not once per episode (the old N+1).
	if got := translationCalls.Load(); got != 1 {
		t.Fatalf("bulk translation calls = %d, want 1 (no per-episode N+1)", got)
	}
}

func TestGetEpisodes_SkipsTranslationWhenLanguageMatchesOriginal(t *testing.T) {
	t.Parallel()

	var translationCalls atomic.Int32
	server := newTranslationTestServer(t, &translationCalls)
	defer server.Close()

	client := NewClient(1000)
	client.SetBaseURL(server.URL)
	p := NewProviderWithClient(client)

	episodes, err := p.GetEpisodes(context.Background(), metadata.EpisodesRequest{
		ProviderIDs:  map[string]string{"tvdb": "100"},
		SeasonNumber: 1,
		Language:     "ja", // matches originalLanguage "jpn"
	})
	if err != nil {
		t.Fatalf("GetEpisodes() error = %v", err)
	}
	if len(episodes) != 3 {
		t.Fatalf("len(episodes) = %d, want 3", len(episodes))
	}
	// Should use original data.
	if episodes[0].Title != "Japanese Ep 1" {
		t.Fatalf("episodes[0].Title = %q, want %q", episodes[0].Title, "Japanese Ep 1")
	}
	if translationCalls.Load() != 0 {
		t.Fatalf("translation endpoint called %d times, want 0", translationCalls.Load())
	}
}

func TestGetEpisodes_PartialTranslationFailureKeepsOriginalData(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data":   map[string]any{"token": "test-token"},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/series/100/episodes/official":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"series": map[string]any{"id": 100, "originalLanguage": "jpn"},
					"episodes": []map[string]any{
						{"id": 301, "name": "JP Ep 1", "overview": "JP ov 1", "number": 1, "seasonNumber": 1},
						{"id": 302, "name": "JP Ep 2", "overview": "JP ov 2", "number": 2, "seasonNumber": 1},
					},
				},
				"links": map[string]any{"next": nil},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/series/100/episodes/official/eng":
			// Translated bulk list: ep 301 is translated; ep 302 has no
			// translation (empty name/overview), so its original must be kept.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"series": map[string]any{"id": 100, "originalLanguage": "jpn"},
					"episodes": []map[string]any{
						{"id": 301, "name": "English Ep 1", "overview": "EN ov 1", "number": 1, "seasonNumber": 1},
						{"id": 302, "name": "", "overview": "", "number": 2, "seasonNumber": 1},
					},
				},
				"links": map[string]any{"next": nil},
			})

		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := NewClient(1000)
	client.SetBaseURL(server.URL)
	p := NewProviderWithClient(client)

	episodes, err := p.GetEpisodes(context.Background(), metadata.EpisodesRequest{
		ProviderIDs:  map[string]string{"tvdb": "100"},
		SeasonNumber: 1,
		Language:     "en",
	})
	if err != nil {
		t.Fatalf("GetEpisodes() error = %v", err)
	}
	if len(episodes) != 2 {
		t.Fatalf("len(episodes) = %d, want 2", len(episodes))
	}

	// Episode 1 should be translated.
	if episodes[0].Title != "English Ep 1" {
		t.Errorf("episodes[0].Title = %q, want %q", episodes[0].Title, "English Ep 1")
	}
	// Episode 2 should keep original data after translation failure.
	if episodes[1].Title != "JP Ep 2" {
		t.Errorf("episodes[1].Title = %q, want %q (original kept after failure)", episodes[1].Title, "JP Ep 2")
	}
	if episodes[1].Overview != "JP ov 2" {
		t.Errorf("episodes[1].Overview = %q, want %q (original kept after failure)", episodes[1].Overview, "JP ov 2")
	}
	// Only the untranslated episode reports its text as Japanese.
	if episodes[0].TitleLanguage != "" || episodes[0].OverviewLanguage != "" {
		t.Errorf("episodes[0] languages = %q/%q, want empty for translated text", episodes[0].TitleLanguage, episodes[0].OverviewLanguage)
	}
	if episodes[1].TitleLanguage != "ja" || episodes[1].OverviewLanguage != "ja" {
		t.Errorf("episodes[1] languages = %q/%q, want ja/ja for original text", episodes[1].TitleLanguage, episodes[1].OverviewLanguage)
	}
}

// A language TVDB has no code for is fetched in English, so the translated
// text is marked English.
func TestGetEpisodes_MarksFallbackTranslationLanguage(t *testing.T) {
	t.Parallel()

	server := newTranslationTestServer(t, nil)
	defer server.Close()

	client := NewClient(1000)
	client.SetBaseURL(server.URL)
	episodes, err := NewProviderWithClient(client).GetEpisodes(context.Background(), metadata.EpisodesRequest{
		ProviderIDs:  map[string]string{"tvdb": "100"},
		SeasonNumber: 1,
		Language:     "is",
	})
	if err != nil {
		t.Fatalf("GetEpisodes() error = %v", err)
	}
	if len(episodes) == 0 || episodes[0].Title != "English Ep 1" || episodes[0].TitleLanguage != "en" || episodes[0].OverviewLanguage != "en" {
		t.Fatalf("episodes[0] = %q (%q/%q), want English text marked en", episodes[0].Title, episodes[0].TitleLanguage, episodes[0].OverviewLanguage)
	}
}

func TestGetSeriesMetadata_MarksOverviewLanguageWhenUntranslated(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		translations map[string]any
		wantOverview string
		wantLanguage string
	}{
		{
			name:         "base record",
			wantOverview: "Japanese overview",
			wantLanguage: "ja",
		},
		{
			name: "embedded translation in a third language",
			translations: map[string]any{"overviewTranslations": []map[string]any{
				{"language": "eng", "overview": "English overview", "isPrimary": true},
			}},
			wantOverview: "English overview",
			wantLanguage: "en",
		},
		{
			name: "requested language",
			translations: map[string]any{"overviewTranslations": []map[string]any{
				{"language": "eng", "overview": "English overview", "isPrimary": true},
				{"language": "swe", "overview": "Svensk beskrivning"},
			}},
			wantOverview: "Svensk beskrivning",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/login":
					_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"token": "test-token"}})
				case r.Method == http.MethodGet && r.URL.Path == "/series/100/extended":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"status": "success",
						"data": map[string]any{
							"id": 100, "name": "Original Japanese Title", "overview": "Japanese overview",
							"originalLanguage": "jpn", "year": "2016", "translations": tt.translations,
						},
					})
				case r.Method == http.MethodGet && r.URL.Path == "/series/100/translations/swe":
					http.NotFound(w, r)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			client := NewClient(1000)
			client.SetBaseURL(server.URL)
			result, err := NewProviderWithClient(client).GetMetadata(context.Background(), metadata.MetadataRequest{
				ProviderIDs: map[string]string{"tvdb": "100"},
				ContentType: "series",
				Language:    "sv",
			})
			if err != nil {
				t.Fatalf("GetMetadata() error = %v", err)
			}
			if result.Overview != tt.wantOverview || result.OverviewLanguage != tt.wantLanguage {
				t.Fatalf("overview = %q (%q), want %q (%q)", result.Overview, result.OverviewLanguage, tt.wantOverview, tt.wantLanguage)
			}
		})
	}
}

// TestGetEpisodes_CachesAcrossSeasons verifies the bulk endpoint is fetched once
// for a multi-season series even when the server requests each season
// separately — the cache prevents a full-series re-fetch per season.
func TestGetEpisodes_CachesAcrossSeasons(t *testing.T) {
	t.Parallel()

	var baseCalls, transCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success", "data": map[string]any{"token": "test-token"},
			})

		case r.URL.Path == "/series/100/episodes/official":
			baseCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"series": map[string]any{"id": 100, "originalLanguage": "jpn"},
					"episodes": []map[string]any{
						{"id": 301, "name": "JP S1E1", "number": 1, "seasonNumber": 1},
						{"id": 401, "name": "JP S2E1", "number": 1, "seasonNumber": 2},
					},
				},
				"links": map[string]any{"next": nil},
			})

		case r.URL.Path == "/series/100/episodes/official/eng":
			transCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"series": map[string]any{"id": 100, "originalLanguage": "jpn"},
					"episodes": []map[string]any{
						{"id": 301, "name": "EN S1E1", "number": 1, "seasonNumber": 1},
						{"id": 401, "name": "EN S2E1", "number": 1, "seasonNumber": 2},
					},
				},
				"links": map[string]any{"next": nil},
			})

		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := NewClient(1000)
	client.SetBaseURL(server.URL)
	p := NewProviderWithClient(client)

	for _, season := range []int{1, 2} {
		eps, err := p.GetEpisodes(context.Background(), metadata.EpisodesRequest{
			ProviderIDs:  map[string]string{"tvdb": "100"},
			SeasonNumber: season,
			Language:     "en",
		})
		if err != nil {
			t.Fatalf("GetEpisodes(season=%d) error = %v", season, err)
		}
		if len(eps) != 1 {
			t.Fatalf("season %d: len(episodes) = %d, want 1", season, len(eps))
		}
		wantTitle := map[int]string{1: "EN S1E1", 2: "EN S2E1"}[season]
		if eps[0].Title != wantTitle {
			t.Errorf("season %d: Title = %q, want %q", season, eps[0].Title, wantTitle)
		}
	}

	// Despite two GetEpisodes calls, each bulk endpoint is fetched exactly once.
	if got := baseCalls.Load(); got != 1 {
		t.Errorf("base bulk calls = %d, want 1 (cache should serve season 2)", got)
	}
	if got := transCalls.Load(); got != 1 {
		t.Errorf("translated bulk calls = %d, want 1 (cache should serve season 2)", got)
	}
}

// TestGetEpisodes_Paginates verifies a series whose episodes span multiple pages
// is fully assembled across pages.
func TestGetEpisodes_Paginates(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success", "data": map[string]any{"token": "test-token"},
			})

		case r.URL.Path == "/series/100/episodes/official":
			page := r.URL.Query().Get("page")
			if page == "0" {
				next := "page1"
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": "success",
					"data": map[string]any{
						"series": map[string]any{"id": 100, "originalLanguage": "eng"},
						"episodes": []map[string]any{
							{"id": 301, "name": "Ep 1", "number": 1, "seasonNumber": 1},
						},
					},
					"links": map[string]any{"next": next},
				})
				return
			}
			// page 1 (final).
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"series": map[string]any{"id": 100, "originalLanguage": "eng"},
					"episodes": []map[string]any{
						{"id": 302, "name": "Ep 2", "number": 2, "seasonNumber": 1},
					},
				},
				"links": map[string]any{"next": nil},
			})

		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := NewClient(1000)
	client.SetBaseURL(server.URL)
	p := NewProviderWithClient(client)

	// Language "en" matches originalLanguage "eng" → base list only, two pages.
	eps, err := p.GetEpisodes(context.Background(), metadata.EpisodesRequest{
		ProviderIDs:  map[string]string{"tvdb": "100"},
		SeasonNumber: 1,
		Language:     "en",
	})
	if err != nil {
		t.Fatalf("GetEpisodes() error = %v", err)
	}
	if len(eps) != 2 {
		t.Fatalf("len(episodes) = %d, want 2 (both pages assembled)", len(eps))
	}
	if eps[0].Title != "Ep 1" || eps[1].Title != "Ep 2" {
		t.Errorf("titles = [%q, %q], want [Ep 1, Ep 2]", eps[0].Title, eps[1].Title)
	}
}

func TestGetSeriesMetadataCarriesShowStatus(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data":   map[string]any{"token": "test-token"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/series/100/extended":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"id":       100,
					"name":     "Series",
					"overview": "Series overview",
					"status": map[string]any{
						"id":   1,
						"name": "Continuing",
					},
				},
			})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()

	client := NewClient(1000)
	client.SetBaseURL(server.URL)
	p := NewProviderWithClient(client)

	result, err := p.GetMetadata(context.Background(), metadata.MetadataRequest{
		ProviderIDs: map[string]string{"tvdb": "100"},
		ContentType: "series",
	})
	if err != nil {
		t.Fatalf("GetMetadata() error = %v", err)
	}
	if result.ShowStatus != "Continuing" {
		t.Fatalf("ShowStatus = %q, want %q", result.ShowStatus, "Continuing")
	}
}

// TVDB lists a translation's aliases in nameTranslations beside the
// translation itself, marked isAlias, and the French translation of an English
// series is often named exactly like the original (Friends, aliased "Entre
// amis"). The title must be the translation's name, reported in the requested
// language, so the server does not swap in an alias.
func TestGetMetadata_UsesTranslationNameNotAlias(t *testing.T) {
	t.Parallel()

	english := map[string]any{"language": "eng", "name": "Friends", "isPrimary": true}
	french := map[string]any{"language": "fra", "name": "Friends"}
	alias := map[string]any{"language": "fra", "name": "Entre amis", "isAlias": true}
	portugal := map[string]any{"language": "por", "name": "Friends"}
	brazil := map[string]any{"language": "pt", "name": "Uma Família da Pesada"}
	frenchRecord := map[string]any{"language": "fra", "name": "Friends", "aliases": []string{"Entre amis"}}
	tests := []struct {
		name             string
		contentType      string
		language         string
		originalLanguage string
		translations     []map[string]any
		overviews        []map[string]any
		wantOverview     string
		wantOverviewLang string
		endpoint         map[string]any // the dedicated translation record; nil answers 404
		endpointCode     string
		baseEndpoint     map[string]any
		wantTitle        string // default "Friends"
		wantLanguage     string
		wantFallback     bool
	}{
		{
			name: "series translation named like the original", contentType: "series", language: "fr", originalLanguage: "eng",
			translations: []map[string]any{english, french, alias}, wantLanguage: "fr",
		},
		{
			name: "series alias listed first", contentType: "series", language: "fr", originalLanguage: "eng",
			translations: []map[string]any{english, alias, french}, wantLanguage: "fr",
		},
		{
			name: "movie translation named like the original", contentType: "movie", language: "fr", originalLanguage: "eng",
			translations: []map[string]any{english, alias, french}, wantLanguage: "fr",
		},
		{
			name: "translation only from the dedicated endpoint", contentType: "series", language: "fr", originalLanguage: "eng",
			translations: []map[string]any{english, alias}, endpoint: frenchRecord, wantLanguage: "fr",
		},
		{
			name: "series with only an alias", contentType: "series", language: "fr", originalLanguage: "eng",
			translations: []map[string]any{english, alias}, wantLanguage: "en", wantFallback: true,
		},
		{
			// toLang3 has no code for Catalan and asks for English instead.
			name: "endpoint answers in another language", contentType: "series", language: "ca", originalLanguage: "spa",
			translations: []map[string]any{english}, endpoint: map[string]any{"language": "eng", "name": "English", "overview": "English overview"},
			wantLanguage: "es", wantFallback: true, wantOverview: "English overview", wantOverviewLang: "en",
		},
		{
			name: "English fallback cannot displace Catalan overview", contentType: "movie", language: "ca", originalLanguage: "spa",
			overviews:    []map[string]any{{"language": "ca", "overview": "Catalan overview"}},
			endpoint:     map[string]any{"language": "eng", "overview": "English overview"},
			wantLanguage: "es", wantFallback: true, wantOverview: "Catalan overview",
		},
		{
			name: "translated title still needs French overview", contentType: "movie", language: "fr", originalLanguage: "eng",
			translations: []map[string]any{french}, overviews: []map[string]any{{"language": "eng", "overview": "English overview"}},
			endpoint:     map[string]any{"language": "fra", "overview": "French overview"},
			wantLanguage: "fr", wantOverview: "French overview",
		},
		{
			name: "native title still needs French overview", contentType: "movie", language: "fr", originalLanguage: "fra",
			overviews:    []map[string]any{{"language": "eng", "overview": "English overview"}},
			endpoint:     map[string]any{"language": "fra", "overview": "French overview"},
			wantLanguage: "fr", wantOverview: "French overview",
		},
		{
			name: "movie with native title and Portugal overview gets Brazilian overview", contentType: "movie", language: "pt-BR", originalLanguage: "pt",
			overviews:    []map[string]any{{"language": "por", "overview": "Portugal"}},
			endpointCode: "pt", endpoint: map[string]any{"language": "pt", "name": "Replacement", "overview": "Brazil"},
			wantLanguage: "pt", wantOverview: "Brazil",
		},
		{
			name: "series gets Traditional overview despite embedded Simplified overview", contentType: "series", language: "zh-Hant", originalLanguage: "eng",
			translations: []map[string]any{{"language": "zhtw", "name": "六人行"}},
			overviews:    []map[string]any{{"language": "zho", "overview": "Simplified"}},
			endpointCode: "zhtw", endpoint: map[string]any{"language": "zhtw", "overview": "Traditional"},
			wantTitle: "六人行", wantLanguage: "zh", wantOverview: "Traditional",
		},
		{
			name: "movie with Brazilian title still needs base overview after 404", contentType: "movie", language: "pt-BR", originalLanguage: "eng",
			translations: []map[string]any{brazil}, overviews: []map[string]any{{"language": "pt", "overview": "   "}},
			endpointCode: "pt", baseEndpoint: map[string]any{"language": "por", "name": "Other", "overview": "Portugal"},
			wantTitle: "Uma Família da Pesada", wantLanguage: "pt", wantOverview: "Portugal",
		},
		{
			name: "series keeps fallback title and gets base overview after 404", contentType: "series", language: "pt-BR", originalLanguage: "eng",
			translations: []map[string]any{portugal}, endpointCode: "pt",
			baseEndpoint: map[string]any{"language": "por", "overview": "Portugal"},
			wantLanguage: "pt", wantFallback: true, wantOverview: "Portugal",
		},
		{
			name: "blank endpoint overview preserves embedded fallback", contentType: "movie", language: "pt-BR", originalLanguage: "eng",
			overviews:    []map[string]any{{"language": "por", "overview": "Portugal"}},
			endpointCode: "pt", endpoint: map[string]any{"language": "pt", "name": "Brazil", "overview": "  "},
			wantTitle: "Brazil", wantLanguage: "pt", wantOverview: "Portugal",
		},
		{
			name: "Brazilian endpoint beats embedded Portugal title", contentType: "movie", language: "pt-BR", originalLanguage: "eng",
			translations: []map[string]any{portugal}, endpointCode: "pt", endpoint: brazil,
			wantTitle: "Uma Família da Pesada", wantLanguage: "pt",
		},
		{
			name: "missing Brazilian endpoint keeps Portugal endpoint fallback", contentType: "movie", language: "pt-BR", originalLanguage: "eng",
			endpointCode: "pt", baseEndpoint: map[string]any{"language": "por", "name": "Amigos"},
			wantTitle: "Amigos", wantLanguage: "pt", wantFallback: true,
		},
		{
			name: "Brazilian endpoint title is a fallback in Portugal", contentType: "movie", language: "pt-PT", originalLanguage: "eng",
			endpointCode: "por", endpoint: brazil, wantTitle: "Uma Família da Pesada", wantLanguage: "pt", wantFallback: true,
		},
		{
			name: "embedded Portugal title survives absent Brazilian translation", contentType: "series", language: "pt-BR", originalLanguage: "eng",
			translations: []map[string]any{{"language": "por", "name": "Amigos"}}, endpointCode: "pt",
			overviews: []map[string]any{{"language": "por", "overview": "Portugal"}},
			wantTitle: "Amigos", wantLanguage: "pt", wantFallback: true, wantOverview: "Portugal",
		},
		{
			name: "Traditional Chinese endpoint beats Simplified original", contentType: "movie", language: "zh-Hant-CN", originalLanguage: "zho",
			endpointCode: "zhtw", endpoint: map[string]any{"language": "zhtw", "name": "六人行"}, wantTitle: "六人行", wantLanguage: "zh",
		},
		{
			name: "Traditional Chinese embedded title is a Simplified fallback", contentType: "movie", language: "zh-Hans", originalLanguage: "eng",
			translations: []map[string]any{{"language": "zhtw", "name": "六人行"}}, endpointCode: "zho",
			wantTitle: "六人行", wantLanguage: "zh", wantFallback: true,
		},
		{
			// TVDB's "por" is Portuguese as used in Portugal and "pt" is Brazilian.
			name: "Brazilian Portuguese", endpointCode: "pt", contentType: "series", language: "pt-BR", originalLanguage: "eng",
			translations: []map[string]any{english, portugal, brazil}, wantTitle: "Uma Família da Pesada", wantLanguage: "pt",
			overviews: []map[string]any{{"language": "por", "overview": "Portugal"}, {"language": "pt", "overview": "Brazil"}}, wantOverview: "Brazil",
		},
		{
			name: "Portuguese as used in Portugal", contentType: "series", language: "pt-PT", originalLanguage: "eng",
			translations: []map[string]any{english, brazil, portugal}, wantLanguage: "pt",
		},
		{
			// The script subtag picks TVDB's Traditional Chinese ("zhtw") over Simplified ("zho").
			name: "Traditional Chinese with a region", endpointCode: "zhtw", contentType: "series", language: "zh-Hant-TW", originalLanguage: "eng",
			translations: []map[string]any{english, {"language": "zho", "name": "老友记"}, {"language": "zhtw", "name": "六人行"}},
			overviews:    []map[string]any{{"language": "zho", "overview": "Simplified"}, {"language": "zhtw", "overview": "Traditional"}},
			wantTitle:    "六人行", wantLanguage: "zh", wantOverview: "Traditional",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			base := "/series/100"
			if tt.contentType == "movie" {
				base = "/movies/100"
			}
			endpointCode := tt.endpointCode
			if endpointCode == "" {
				endpointCode = toLang3(tt.language)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/login":
					_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"token": "test-token"}})
				case r.Method == http.MethodGet && r.URL.Path == base+"/extended":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"status": "success",
						"data": map[string]any{
							"id": 100, "name": "Friends", "overview": "Original overview",
							"originalLanguage": tt.originalLanguage, "year": "1994",
							"translations": map[string]any{"nameTranslations": tt.translations, "overviewTranslations": tt.overviews},
						},
					})
				case r.Method == http.MethodGet && r.URL.Path == base+"/translations/"+endpointCode:
					if tt.endpoint == nil {
						http.NotFound(w, r)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": tt.endpoint})
				case tt.baseEndpoint != nil && r.Method == http.MethodGet && r.URL.Path == base+"/translations/"+toLang3(tt.language):
					_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": tt.baseEndpoint})
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			client := NewClient(1000)
			client.SetBaseURL(server.URL)
			result, err := NewProviderWithClient(client).GetMetadata(context.Background(), metadata.MetadataRequest{
				ProviderIDs: map[string]string{"tvdb": "100"},
				ContentType: tt.contentType,
				Language:    tt.language,
			})
			if err != nil {
				t.Fatalf("GetMetadata() error = %v", err)
			}
			// The SDK flags overviews in a different ISO 639-1 language. Both
			// Portuguese variants are pt even when one stands in for the other.
			if tt.wantOverview != "" && (result.Overview != tt.wantOverview || result.OverviewLanguage != tt.wantOverviewLang) {
				t.Errorf("overview = %q (%q), want %q (%q)", result.Overview, result.OverviewLanguage, tt.wantOverview, tt.wantOverviewLang)
			}
			wantTitle := tt.wantTitle
			if wantTitle == "" {
				wantTitle = "Friends"
			}
			if result.Title != wantTitle || result.TitleLanguage != tt.wantLanguage || result.TitleIsFallback != tt.wantFallback {
				t.Fatalf("title = %q (language %q, fallback %v), want %q (language %q, fallback %v)",
					result.Title, result.TitleLanguage, result.TitleIsFallback, wantTitle, tt.wantLanguage, tt.wantFallback)
			}
		})
	}
}
