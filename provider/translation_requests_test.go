package provider

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/Silo-Server/silo-plugin-tvdb/metadata"
)

// noTranslationBody is TVDB's answer, with status 404, when it has no translation.
const noTranslationBody = `{"status":"failure","message":"NotFoundException: error fetching translation","data":null}`

// translationServer serves one Japanese series and records every translation
// request. answer returns the status and body for a translation path.
func translationServer(t *testing.T, seasons string, answer func(path string, call int) (int, string)) (*Provider, func() map[string]int) {
	t.Helper()
	var mu sync.Mutex
	calls := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/login":
			_, _ = fmt.Fprint(w, `{"status":"success","data":{"token":"test-token"}}`)
		case r.URL.Path == "/series/100/extended":
			_, _ = fmt.Fprintf(w, `{"status":"success","data":{"id":100,"name":"Original","originalLanguage":"jpn","seasons":[%s]}}`, seasons)
		case strings.Contains(r.URL.Path, "/translations/"):
			mu.Lock()
			calls[r.URL.Path]++
			call := calls[r.URL.Path]
			mu.Unlock()
			status, body := answer(r.URL.Path, call)
			w.WriteHeader(status)
			_, _ = fmt.Fprint(w, body)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	client := NewClient(1000)
	client.SetBaseURL(server.URL)
	return NewProviderWithClient(client), func() map[string]int {
		mu.Lock()
		defer mu.Unlock()
		return maps.Clone(calls)
	}
}

// The server lists a series' seasons again for every season or episode it
// refreshes, and TVDB allows few requests a second.
func TestGetSeasonsAsksForEachTranslationOnce(t *testing.T) {
	t.Parallel()

	const official = `"type":{"id":1,"type":"official"}`
	provider, calls := translationServer(t, strings.Join([]string{
		`{"id":201,"number":1,` + official + `,"nameTranslations":["deu,eng,spa"],"overviewTranslations":["deu"]}`,
		`{"id":202,"number":2,` + official + `,"nameTranslations":["deu"],"overviewTranslations":["spa","eng"]}`,
		`{"id":203,"number":3,` + official + `,"nameTranslations":["deu,spa"],"overviewTranslations":[]}`,
		`{"id":204,"number":4,` + official + `,"nameTranslations":["deu"],"overviewTranslations":null}`,
		`{"id":205,"number":5,` + official + `,"nameTranslations":{"deu":true},"overviewTranslations":[]}`,
		`{"id":206,"number":6,` + official + `}`,
		`{"id":207,"number":7,` + official + `,"nameTranslations":[null],"overviewTranslations":[]}`,
	}, ","), func(path string, _ int) (int, string) {
		if path == "/seasons/203/translations/eng" || path == "/seasons/206/translations/eng" {
			return http.StatusNotFound, noTranslationBody
		}
		id := strings.Split(path, "/")[2]
		return http.StatusOK, fmt.Sprintf(`{"status":"success","data":{"name":"Name %s","overview":"Overview %s","language":"eng"}}`, id, id)
	})

	want := []metadata.SeasonResult{
		{SeasonNumber: 1, Title: "Name 201", Overview: "Overview 201"},
		{SeasonNumber: 2, Title: "Name 202", Overview: "Overview 202"},
		{SeasonNumber: 3}, // TVDB lists other languages only.
		{SeasonNumber: 4, Title: "Name 204", Overview: "Overview 204"},
		{SeasonNumber: 5, Title: "Name 205", Overview: "Overview 205"},
		{SeasonNumber: 6}, // TVDB doesn't say, and has none.
		{SeasonNumber: 7, Title: "Name 207", Overview: "Overview 207"},
	}
	for range 2 {
		seasons, err := provider.GetSeasons(context.Background(), metadata.SeasonsRequest{
			ProviderIDs: map[string]string{"tvdb": "100"}, Language: "en",
		})
		if err != nil {
			t.Fatalf("GetSeasons() error = %v", err)
		}
		if !reflect.DeepEqual(seasons, want) {
			t.Fatalf("seasons = %+v, want %+v", seasons, want)
		}
	}

	wantCalls := map[string]int{}
	for _, id := range []int{201, 202, 204, 205, 206, 207} {
		wantCalls[fmt.Sprintf("/seasons/%d/translations/eng", id)] = 1
	}
	if got := calls(); !reflect.DeepEqual(got, wantCalls) {
		t.Fatalf("translation requests = %v, want %v", got, wantCalls)
	}
}

// Search and GetMetadata of one refresh both look for the title. TVDB's "none"
// is an answer to keep; a failure is not.
func TestMissingTitleTranslationIsRememberedButFailureIsNot(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		status      int
		body        string // the first answer; later ones have the title
		second      string
		wantRequest int
	}{
		{"none", http.StatusNotFound, noTranslationBody, "Original", 1},
		{"client error", http.StatusBadRequest, `{"message":"failed"}`, "Titre", 2},
		{"404 page from a gateway", http.StatusNotFound, "<html>not found</html>", "Titre", 2},
		{"404 JSON from a gateway", http.StatusNotFound, `{"message":"no route matched"}`, "Titre", 2},
		{"unrelated gateway exception", http.StatusNotFound, `{"status":"failure","message":"RouteNotFoundException: error fetching translation"}`, "Titre", 2},
		{"blank translation", http.StatusOK, `{"status":"success","data":{"name":"  ","overview":"\t"}}`, "Titre", 2},
		{"failure with status 200", http.StatusOK, `{"status":"failure","data":null}`, "Titre", 2},
		{"success without data", http.StatusOK, `{"status":"success","data":null}`, "Titre", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			provider, calls := translationServer(t, "", func(_ string, call int) (int, string) {
				if call == 1 {
					return tc.status, tc.body
				}
				return http.StatusOK, `{"status":"success","data":{"name":"Titre","language":"fra"}}`
			})
			ids := map[string]string{"tvdb": "100"}

			found, err := provider.Search(context.Background(), metadata.SearchQuery{ProviderIDs: ids, ContentType: "series", Language: "fr"})
			if err != nil || len(found) != 1 || found[0].Name != "Original" {
				t.Fatalf("Search() = %+v, %v, want the original title", found, err)
			}
			for range 2 {
				result, err := provider.GetMetadata(context.Background(), metadata.MetadataRequest{ProviderIDs: ids, ContentType: "series", Language: "fr"})
				if err != nil {
					t.Fatalf("GetMetadata() error = %v", err)
				}
				if result.Title != tc.second {
					t.Fatalf("GetMetadata() title = %q, want %q", result.Title, tc.second)
				}
			}
			if got := calls()["/series/100/translations/fra"]; got != tc.wantRequest {
				t.Fatalf("translation requests = %d, want %d", got, tc.wantRequest)
			}
		})
	}
}
