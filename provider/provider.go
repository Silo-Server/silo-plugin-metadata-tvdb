package provider

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/Silo-Server/silo-plugin-tvdb/metadata"
	"github.com/Silo-Server/silo-plugin-tvdb/models"
)

const (
	maxCast              = 20
	officialSeasonTypeID = 1
)

// officialSeasonType is TVDB's "Aired Order" season-type slug,
// used by the bulk episodes endpoint to mirror the prior season filter.
const officialSeasonType = "official"

// Provider implements SearchProvider, MetadataProvider, ImageProvider,
// and EpisodeProvider for the TVDB v4 API.
type Provider struct {
	client *Client
}

// NewProvider creates a TVDB provider using the built-in project API key.
func NewProvider() *Provider {
	return &Provider{client: NewClient(10)}
}

// NewProviderWithClient creates a TVDB provider with a pre-configured client.
func NewProviderWithClient(c *Client) *Provider {
	return &Provider{client: c}
}

// SetMetadataProxyURL routes provider requests through a Silo metadata proxy,
// or restores direct TVDB access when the URL is empty.
func (p *Provider) SetMetadataProxyURL(proxyURL string) error {
	return p.client.SetProxyURL(proxyURL)
}

func (p *Provider) Slug() string       { return "tvdb" }
func (p *Provider) Name() string       { return "TheTVDB" }
func (p *Provider) ForTypes() []string { return []string{"movie", "series"} }

// ---------------------------------------------------------------------------
// SearchProvider
// ---------------------------------------------------------------------------

func (p *Provider) Search(ctx context.Context, query metadata.SearchQuery) ([]metadata.SearchResult, error) {
	// Direct TVDB ID.
	if tvdbID := query.ProviderIDs["tvdb"]; tvdbID != "" {
		id, err := strconv.Atoi(tvdbID)
		if err != nil {
			return nil, fmt.Errorf("tvdb: invalid TVDB ID %q: %w", tvdbID, err)
		}
		return p.searchByID(ctx, id, query.ContentType, query.Language)
	}

	// IMDb ID lookup.
	if imdbID := query.ProviderIDs["imdb"]; imdbID != "" {
		id, err := p.findByRemoteID(ctx, imdbID, query.ContentType)
		if err != nil || id == 0 {
			return nil, err
		}
		return p.searchByID(ctx, id, query.ContentType, query.Language)
	}

	// TMDB ID lookup.
	if tmdbID := query.ProviderIDs["tmdb"]; tmdbID != "" {
		id, err := p.findByRemoteID(ctx, tmdbID, query.ContentType)
		if err != nil || id == 0 {
			return nil, err
		}
		return p.searchByID(ctx, id, query.ContentType, query.Language)
	}

	// Title search.
	if query.Title != "" {
		return p.searchByTitle(ctx, query)
	}

	return nil, nil
}

func (p *Provider) searchByID(ctx context.Context, id int, contentType, language string) ([]metadata.SearchResult, error) {
	switch contentType {
	case "movie":
		movie, err := p.getMovieMetadata(ctx, id, language)
		if err != nil {
			return nil, err
		}
		return []metadata.SearchResult{searchResultFromMetadata(movie, p.Slug())}, nil
	case "series":
		series, err := p.getSeriesMetadata(ctx, id, language)
		if err != nil {
			return nil, err
		}
		return []metadata.SearchResult{searchResultFromMetadata(series, p.Slug())}, nil
	}
	return nil, nil
}

func (p *Provider) searchByTitle(ctx context.Context, query metadata.SearchQuery) ([]metadata.SearchResult, error) {
	results, err := p.client.Search(ctx, query.Title, query.ContentType)
	if err != nil {
		return nil, err
	}

	var out []metadata.SearchResult
	for _, r := range results {
		ids := map[string]string{"tvdb": r.TVDBID}
		fillRemoteIDs(ids, r.RemoteIDs)
		out = append(out, metadata.SearchResult{
			Name:             r.Name,
			OriginalTitle:    r.Name,
			TitleAliases:     stringAliases(r.Aliases),
			TitleLanguage:    toLang1(r.PrimaryLanguage),
			TitleIsFallback:  strings.TrimSpace(query.Language) != "" && !languageMatches(query.Language, r.PrimaryLanguage),
			OriginalLanguage: toLang1(r.PrimaryLanguage),
			Year:             extractYear(r.Year),
			ProviderIDs:      ids,
			ImageURL:         r.ImageURL,
			Overview:         r.Overview,
			Provider:         p.Slug(),
		})
	}
	return out, nil
}

func searchResultFromMetadata(result *metadata.MetadataResult, provider string) metadata.SearchResult {
	return metadata.SearchResult{
		Name:             result.Title,
		OriginalTitle:    result.OriginalTitle,
		TitleAliases:     append([]metadata.TitleAlias(nil), result.TitleAliases...),
		TitleLanguage:    result.TitleLanguage,
		TitleIsFallback:  result.TitleIsFallback,
		OriginalLanguage: result.OriginalLanguage,
		Year:             result.Year,
		ProviderIDs:      result.ProviderIDs,
		ImageURL:         result.PosterPath,
		Overview:         result.Overview,
		Provider:         provider,
	}
}

func stringAliases(values []string) []metadata.TitleAlias {
	aliases := make([]metadata.TitleAlias, 0, len(values))
	for _, value := range values {
		aliases = appendTitleAlias(aliases, value, "", "alternate")
	}
	return aliases
}

func extendedAliases(localized, original, originalLanguage string, values []Alias, translations *TranslationData) []metadata.TitleAlias {
	aliases := make([]metadata.TitleAlias, 0, len(values)+1)
	if !strings.EqualFold(strings.TrimSpace(localized), strings.TrimSpace(original)) {
		aliases = appendTitleAlias(aliases, original, toLang1(originalLanguage), "original")
	}
	for _, value := range values {
		aliases = appendTitleAlias(aliases, value.Name, toLang1(value.Language), "alternate")
	}
	if translations != nil {
		for _, translation := range translations.NameTranslations {
			kind := "localized"
			if translation.IsAlias {
				kind = "alternate"
			}
			aliases = appendTitleAlias(aliases, translation.Name, toLang1(translation.Language), kind)
		}
	}
	return aliases
}

// localizedTitles lists TVDB's title in each language it has one for.
func localizedTitles(translations *TranslationData) []metadata.LocalizedTitle {
	if translations == nil {
		return nil
	}
	var titles []metadata.LocalizedTitle
	for _, translation := range translations.NameTranslations {
		if name := strings.TrimSpace(translation.Name); name != "" && !translation.IsAlias {
			titles = append(titles, metadata.LocalizedTitle{Title: name, Language: titleLanguageTag(translation.Language)})
		}
	}
	return titles
}

// localizedDescriptions lists TVDB's overview in each language it has one for.
func localizedDescriptions(translations *TranslationData) []metadata.LocalizedDescription {
	if translations == nil {
		return nil
	}
	var descriptions []metadata.LocalizedDescription
	for _, translation := range translations.OverviewTranslations {
		if overview := strings.TrimSpace(translation.Overview); overview != "" {
			descriptions = append(descriptions, metadata.LocalizedDescription{Overview: overview, Language: titleLanguageTag(translation.Language)})
		}
	}
	return descriptions
}

func appendTitleAlias(aliases []metadata.TitleAlias, title, language, kind string) []metadata.TitleAlias {
	title = strings.TrimSpace(title)
	if title == "" {
		return aliases
	}
	for _, alias := range aliases {
		if strings.EqualFold(strings.TrimSpace(alias.Title), title) {
			return aliases
		}
	}
	return append(aliases, metadata.TitleAlias{Title: title, Language: language, Kind: kind})
}

// textLanguage returns the ISO 639-1 language of text when it is not in the
// requested language, and empty when it is, when the text is empty, or when no
// language was requested or the text's language is unknown.
func textLanguage(requested, language, text string) string {
	if strings.TrimSpace(text) == "" || strings.TrimSpace(requested) == "" ||
		strings.TrimSpace(language) == "" || languageMatches(requested, language) {
		return ""
	}
	return toLang1(language)
}

func (p *Provider) findByRemoteID(ctx context.Context, remoteID, mediaType string) (int, error) {
	results, err := p.client.SearchByRemoteID(ctx, remoteID)
	if err != nil {
		return 0, err
	}
	for _, r := range results {
		switch mediaType {
		case "series":
			if r.Series != nil {
				return r.Series.ID, nil
			}
		case "movie":
			if r.Movie != nil {
				return r.Movie.ID, nil
			}
		}
	}
	return 0, nil
}

// ---------------------------------------------------------------------------
// MetadataProvider
// ---------------------------------------------------------------------------

func (p *Provider) GetMetadata(ctx context.Context, req metadata.MetadataRequest) (*metadata.MetadataResult, error) {
	tvdbID := req.ProviderIDs["tvdb"]
	if tvdbID == "" {
		return nil, nil
	}
	id, err := strconv.Atoi(tvdbID)
	if err != nil {
		return nil, fmt.Errorf("tvdb: invalid TVDB ID %q: %w", tvdbID, err)
	}
	switch req.ContentType {
	case "movie":
		return p.getMovieMetadata(ctx, id, req.Language)
	case "series":
		return p.getSeriesMetadata(ctx, id, req.Language)
	}
	return nil, nil
}

func (p *Provider) GetPersonDetail(ctx context.Context, req metadata.PersonDetailRequest) (*metadata.PersonDetailResult, error) {
	var (
		id  int
		err error
	)

	switch {
	case req.ProviderIDs["tvdb"] != "":
		id, err = strconv.Atoi(req.ProviderIDs["tvdb"])
		if err != nil {
			return nil, fmt.Errorf("tvdb: invalid TVDB person ID %q: %w", req.ProviderIDs["tvdb"], err)
		}
	case req.ProviderIDs["imdb"] != "":
		id, err = p.findPersonByRemoteID(ctx, req.ProviderIDs["imdb"])
	case req.ProviderIDs["tmdb"] != "":
		id, err = p.findPersonByRemoteID(ctx, req.ProviderIDs["tmdb"])
	default:
		return nil, nil
	}
	if err != nil || id == 0 {
		return nil, err
	}

	person, err := p.client.GetPersonExtended(ctx, id)
	if err != nil {
		return nil, err
	}

	providerIDs := map[string]string{"tvdb": strconv.Itoa(person.ID)}
	fillPersonRemoteIDs(providerIDs, person.RemoteIDs)

	return &metadata.PersonDetailResult{
		Name:        person.Name,
		Bio:         findBiography(person.Biographies, req.Language),
		BirthDate:   normalizeDate(person.Birth),
		DeathDate:   normalizeDate(person.Death),
		Birthplace:  person.BirthPlace,
		PhotoPath:   person.Image,
		ProviderIDs: providerIDs,
	}, nil
}

func (p *Provider) getMovieMetadata(ctx context.Context, id int, lang string) (*metadata.MetadataResult, error) {
	movie, err := p.client.GetMovieExtended(ctx, id)
	if err != nil {
		return nil, err
	}

	title := tvdbText{movie.Name, movie.OriginalLanguage}
	overview := findTranslationOverview(movie.Translations, lang)
	if lang != "" && (!title.matches(lang) || overview.needsLookup(lang)) {
		title.selectEmbeddedTitle(movie.Translations, lang)
		if !title.matches(lang) || !overview.matches(lang) {
			if err := title.fetchTranslation(ctx, id, lang, &overview, p.client.GetMovieTranslation); err != nil && !errors.Is(err, errNoTranslation) {
				slog.Warn("tvdb: movie translation fetch failed", "movie_id", id, "lang", lang, "error", err)
			}
		}
	}
	if lang == "" && strings.TrimSpace(title.value) == "" {
		title.value, title.language = defaultMovieTitle(movie.Translations)
	}
	if strings.TrimSpace(title.value) == "" {
		return nil, fmt.Errorf("tvdb: missing title for movie %d", id)
	}

	result := &metadata.MetadataResult{
		HasMetadata:           true,
		Title:                 title.value,
		OriginalTitle:         movie.Name,
		OriginalLanguage:      toLang1(movie.OriginalLanguage),
		TitleAliases:          extendedAliases(title.value, movie.Name, movie.OriginalLanguage, movie.Aliases, movie.Translations),
		TitleAliasesComplete:  true,
		LocalizedTitles:       localizedTitles(movie.Translations),
		LocalizedDescriptions: localizedDescriptions(movie.Translations),
		TitleLanguage:         title.baseLanguage(),
		TitleIsFallback:       lang != "" && !title.matches(lang),
		Overview:              overview.value,
		OverviewLanguage:      textLanguage(lang, overview.baseLanguage(), overview.value),
		Runtime:               movie.Runtime,
		Year:                  extractYear(movie.Year),
		ContentRating:         findContentRating(movie.ContentRatings),
		ProviderIDs:           map[string]string{"tvdb": strconv.Itoa(movie.ID)},
	}

	if movie.FirstRelease != nil && movie.FirstRelease.Date != "" && result.Year == 0 {
		result.Year = extractYear(movie.FirstRelease.Date)
	}

	fillRemoteIDs(result.ProviderIDs, movie.RemoteIDs)

	for _, g := range movie.Genres {
		result.Genres = append(result.Genres, g.Name)
	}
	for _, s := range movie.Studios {
		result.Studios = append(result.Studios, s.Name)
	}
	if movie.OriginalCountry != "" {
		result.Countries = []string{movie.OriginalCountry}
	}

	// Carry the top-level image so it's available even when the artworks
	// sub-response is empty (common for obscure or new titles).
	result.PosterPath = movie.Image

	result.People = convertCharacters(movie.Characters)

	return result, nil
}

func (p *Provider) getSeriesMetadata(ctx context.Context, id int, lang string) (*metadata.MetadataResult, error) {
	series, err := p.client.GetSeriesExtended(ctx, id)
	if err != nil {
		return nil, err
	}

	officialCount := 0
	for _, s := range series.Seasons {
		if isOfficialSeason(s) && s.Number > 0 {
			officialCount++
		}
	}

	title := tvdbText{series.Name, series.OriginalLanguage}
	// The base record's overview is in the series' original language.
	overview := tvdbText{series.Overview, series.OriginalLanguage}
	if strings.TrimSpace(overview.value) == "" {
		overview.value = ""
	}
	if lang != "" && (!title.matches(lang) || overview.needsLookup(lang)) {
		title.selectEmbeddedTitle(series.Translations, lang)
		embedded := findTranslationOverview(series.Translations, lang)
		if embedded.value != "" && (!overview.sameLanguage(lang) || embedded.matches(lang)) {
			overview = embedded
		}
		if !title.matches(lang) || !overview.matches(lang) {
			if err := title.fetchTranslation(ctx, id, lang, &overview, p.client.GetSeriesTranslation); err != nil && !errors.Is(err, errNoTranslation) {
				slog.Warn("tvdb: series translation fetch failed", "series_id", id, "lang", lang, "error", err)
			}
		}
	}

	result := &metadata.MetadataResult{
		HasMetadata:           true,
		Title:                 title.value,
		OriginalTitle:         series.Name,
		OriginalLanguage:      toLang1(series.OriginalLanguage),
		TitleAliases:          extendedAliases(title.value, series.Name, series.OriginalLanguage, series.Aliases, series.Translations),
		TitleAliasesComplete:  true,
		LocalizedTitles:       localizedTitles(series.Translations),
		LocalizedDescriptions: localizedDescriptions(series.Translations),
		TitleLanguage:         title.baseLanguage(),
		TitleIsFallback:       lang != "" && !title.matches(lang),
		Overview:              overview.value,
		OverviewLanguage:      textLanguage(lang, overview.baseLanguage(), overview.value),
		Year:                  extractYear(series.Year),
		ContentRating:         findContentRating(series.ContentRatings),
		SeasonCount:           officialCount,
		FirstAirDate:          series.FirstAired,
		LastAirDate:           series.LastAired,
		AirTime:               series.AirsTime,
		ShowStatus:            series.Status.Name,
		ProviderIDs:           map[string]string{"tvdb": strconv.Itoa(series.ID)},
	}

	fillRemoteIDs(result.ProviderIDs, series.RemoteIDs)

	if series.OriginalNetwork != nil {
		result.Networks = []string{series.OriginalNetwork.Name}
	}
	for _, g := range series.Genres {
		result.Genres = append(result.Genres, g.Name)
	}
	if series.OriginalCountry != "" {
		result.Countries = []string{series.OriginalCountry}
	}

	// Carry the top-level image so it's available even when the artworks
	// sub-response is empty (common for obscure or new titles).
	result.PosterPath = series.Image

	result.People = convertCharacters(series.Characters)

	return result, nil
}

// ---------------------------------------------------------------------------
// ImageProvider
// ---------------------------------------------------------------------------

func (p *Provider) GetImages(ctx context.Context, req metadata.ImageRequest) ([]metadata.RemoteImage, error) {
	tvdbID := req.ProviderIDs["tvdb"]
	if tvdbID == "" {
		return nil, nil
	}
	id, err := strconv.Atoi(tvdbID)
	if err != nil {
		return nil, fmt.Errorf("tvdb: invalid TVDB ID: %w", err)
	}

	var artworks []ArtworkRecord
	primaryPosterURL := ""
	switch req.ContentType {
	case "movie":
		movie, err := p.client.GetMovieExtended(ctx, id)
		if err != nil {
			return nil, err
		}
		artworks = movie.Artworks
		primaryPosterURL = movie.Image
	case "series":
		if req.SeasonNumber != nil {
			return p.seasonGalleryImages(ctx, id, *req.SeasonNumber)
		}
		series, err := p.client.GetSeriesExtended(ctx, id)
		if err != nil {
			return nil, err
		}
		artworks = series.Artworks
		primaryPosterURL = series.Image
	}

	var out []metadata.RemoteImage
	for _, a := range artworks {
		imgType, ok := artworkTypeToImageType(a.Type)
		if !ok {
			continue
		}
		out = append(out, metadata.RemoteImage{
			URL:          a.Image,
			Type:         imgType,
			Language:     toLang1(a.Language),
			Width:        a.Width,
			Height:       a.Height,
			Rating:       float64(a.Score),
			IncludesText: a.IncludesText,
		})
	}
	return ensurePrimaryImage(out, metadata.ImagePoster, primaryPosterURL, "", true), nil
}

func (p *Provider) seasonGalleryImages(ctx context.Context, seriesID, seasonNumber int) ([]metadata.RemoteImage, error) {
	series, err := p.client.GetSeriesExtended(ctx, seriesID)
	if err != nil {
		return nil, err
	}

	seasonID := 0
	for _, season := range series.Seasons {
		if isOfficialSeason(season) && season.Number == seasonNumber &&
			(seasonID == 0 || season.ID < seasonID) {
			seasonID = season.ID
		}
	}
	if seasonID == 0 {
		return nil, nil
	}

	season, err := p.client.GetSeasonExtended(ctx, seasonID)
	if err != nil {
		return nil, err
	}

	primaryURL := strings.TrimSpace(season.Image)
	primaryInArtwork := false
	primaryAccepted := false
	var images []metadata.RemoteImage
	for _, artwork := range season.Artwork {
		isPrimary := primaryURL != "" && artwork.Image == primaryURL
		if isPrimary {
			primaryInArtwork = true
		}
		if !isSeasonPoster(artwork) {
			continue
		}
		if isPrimary {
			primaryAccepted = true
		}
		images = append(images, metadata.RemoteImage{
			URL:          artwork.Image,
			Type:         metadata.ImagePoster,
			Language:     toLang1(artwork.Language),
			Width:        artwork.Width,
			Height:       artwork.Height,
			Rating:       float64(artwork.Score),
			IncludesText: artwork.IncludesText,
		})
	}

	if !primaryInArtwork || primaryAccepted {
		images = ensurePrimaryImage(images, metadata.ImagePoster, primaryURL, "", false)
	}
	for i := range images {
		images[i].SeasonNumber = &seasonNumber
	}
	return images, nil
}

// ---------------------------------------------------------------------------
// EpisodeProvider
// ---------------------------------------------------------------------------

func (p *Provider) GetSeasons(ctx context.Context, req metadata.SeasonsRequest) ([]metadata.SeasonResult, error) {
	tvdbID := req.ProviderIDs["tvdb"]
	if tvdbID == "" {
		return nil, nil
	}
	id, err := strconv.Atoi(tvdbID)
	if err != nil {
		return nil, fmt.Errorf("tvdb: invalid TVDB ID: %w", err)
	}

	series, err := p.client.GetSeriesExtended(ctx, id)
	if err != nil {
		return nil, err
	}

	seasonType, orderSeasons, airedSpecials, err := orderingSeasons(series, id, req.Ordering)
	if err != nil {
		return nil, err
	}
	if airedSpecials {
		// List the aired Specials season only when a special is left for it.
		placed, err := p.placedEpisodeIDs(ctx, id, seasonType)
		if err != nil {
			return nil, err
		}
		aired, err := p.client.getAllSeriesEpisodes(ctx, id, officialSeasonType, "")
		if err != nil {
			return nil, err
		}
		left := false
		for _, ep := range aired.episodes {
			left = left || (ep.SeasonNumber == 0 && !placed[ep.ID])
		}
		if !left {
			kept := orderSeasons[:0]
			for _, season := range orderSeasons {
				if season.Number != 0 {
					kept = append(kept, season)
				}
			}
			orderSeasons = kept
		}
	}

	artworkBySeason := make(map[int][]ArtworkRecord)
	for _, artwork := range series.Artworks {
		if artwork.SeasonID != 0 {
			artworkBySeason[artwork.SeasonID] = append(artworkBySeason[artwork.SeasonID], artwork)
		}
	}

	seasons := make([]metadata.SeasonResult, len(orderSeasons))
	for i, s := range orderSeasons {
		seasons[i] = metadata.SeasonResult{
			SeasonNumber: s.Number,
			PosterPath:   seasonPosterPath(artworkBySeason[s.ID], s.Image, req.Language),
		}
	}

	if needsTranslation(req.Language, series.OriginalLanguage) {
		lang3 := toLang3(req.Language)
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(5)

		for i, s := range orderSeasons {
			if s.lacksTranslation(lang3) {
				continue
			}
			g.Go(func() error {
				tr, err := p.client.GetSeasonTranslation(gctx, s.ID, lang3)
				if err != nil {
					if gctx.Err() != nil {
						return gctx.Err()
					}
					if !errors.Is(err, errNoTranslation) {
						slog.Warn("tvdb: season translation fetch failed", "season_id", s.ID, "lang", lang3, "error", err)
					}
					return nil
				}
				if tr != nil {
					seasons[i].Title = tr.Name
					seasons[i].Overview = tr.Overview
				}
				return nil
			})
		}

		if err := g.Wait(); err != nil {
			return nil, err
		}
	}

	return seasons, nil
}

func (p *Provider) GetEpisodes(ctx context.Context, req metadata.EpisodesRequest) ([]metadata.EpisodeResult, error) {
	tvdbID := req.ProviderIDs["tvdb"]
	if tvdbID == "" {
		return nil, nil
	}
	id, err := strconv.Atoi(tvdbID)
	if err != nil {
		return nil, fmt.Errorf("tvdb: invalid TVDB ID: %w", err)
	}

	seasonType, airedSpecials, err := p.episodeOrderSeasonType(ctx, id, req.Ordering)
	if err != nil {
		return nil, err
	}
	// source is the season type whose episodes serve this season: the
	// order's own, or the aired order for Specials the order has no season for.
	source := seasonType
	if airedSpecials && req.SeasonNumber == 0 {
		source = officialSeasonType
	}

	// Fetch the whole series' episodes in one bulk (paginated, cached) call
	// instead of one translation round-trip per episode.
	base, err := p.client.getAllSeriesEpisodes(ctx, id, source, "")
	if err != nil {
		return nil, err
	}

	// Aired Specials standing in for the order's season 0 leave out the ones
	// the order places in a regular season, so no episode is served twice.
	var placed map[int]bool
	if source != seasonType {
		placed, err = p.placedEpisodeIDs(ctx, id, seasonType)
		if err != nil {
			return nil, err
		}
	}
	var inSeason []EpisodeBaseRecord
	for _, ep := range base.episodes {
		if ep.SeasonNumber == req.SeasonNumber && !placed[ep.ID] {
			inSeason = append(inSeason, ep)
		}
	}
	if len(inSeason) == 0 {
		return nil, nil
	}

	// Another ordering gives each episode its aired-order coordinates. TVDB
	// episode IDs are the same in every season type.
	var aired map[int]EpisodeBaseRecord
	if seasonType != officialSeasonType {
		official := base
		if source != officialSeasonType {
			official, err = p.client.getAllSeriesEpisodes(ctx, id, officialSeasonType, "")
			if err != nil {
				return nil, err
			}
		}
		aired = make(map[int]EpisodeBaseRecord, len(official.episodes))
		for _, ep := range official.episodes {
			aired[ep.ID] = ep
		}
	}

	// When a non-native language is requested, pull the translated bulk list
	// once and index it by episode ID to overlay onto the base records.
	translated := map[int]EpisodeBaseRecord{}
	if needsTranslation(req.Language, base.series.OriginalLanguage) {
		lang3 := toLang3(req.Language)
		tr, err := p.client.getAllSeriesEpisodes(ctx, id, source, lang3)
		if err != nil {
			return nil, err
		}
		for _, ep := range tr.episodes {
			translated[ep.ID] = ep
		}
	}

	var episodes []metadata.EpisodeResult
	for _, ep := range inSeason {
		// The base records are in the series' original language, and a
		// translation is in the language fetched: toLang3 turns a language
		// TVDB has no code for into English.
		title, overview := ep.Name, ep.Overview
		titleLanguage, overviewLanguage := base.series.OriginalLanguage, base.series.OriginalLanguage
		// Overlay the translation only when present, so an episode without a
		// translation keeps its original-language title/overview.
		if tr, ok := translated[ep.ID]; ok {
			if tr.Name != "" {
				title, titleLanguage = tr.Name, toLang3(req.Language)
			}
			if tr.Overview != "" {
				overview, overviewLanguage = tr.Overview, toLang3(req.Language)
			}
		}
		episodeID := strconv.Itoa(ep.ID)
		result := metadata.EpisodeResult{
			ContentID:        episodeID,
			ProviderIDs:      map[string]string{"tvdb": episodeID},
			SeasonNumber:     ep.SeasonNumber,
			EpisodeNumber:    ep.Number,
			Title:            title,
			TitleLanguage:    textLanguage(req.Language, titleLanguage, title),
			Overview:         overview,
			OverviewLanguage: textLanguage(req.Language, overviewLanguage, overview),
			Runtime:          ep.Runtime,
			AirDate:          ep.Aired,
			StillPath:        ep.Image,
		}
		// TVDB reports 0 when the episode has no absolute number, and can give
		// a special one, though the absolute count leaves Specials out.
		if ep.SeasonNumber > 0 && ep.AbsoluteNumber > 0 {
			result.AbsoluteNumber = &ep.AbsoluteNumber
		}
		if airedEp, ok := aired[ep.ID]; ok {
			result.DefaultSeasonNumber = &airedEp.SeasonNumber
			result.DefaultEpisodeNumber = &airedEp.Number
		}
		episodes = append(episodes, result)
	}

	return episodes, nil
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func extractYear(yearStr string) int {
	if len(yearStr) < 4 {
		return 0
	}
	y, err := strconv.Atoi(yearStr[:4])
	if err != nil {
		return 0
	}
	return y
}

// Without a language preference, use the primary translated name or the
// first nonempty name. An alias cannot supply a movie's title.
func defaultMovieTitle(td *TranslationData) (name, language string) {
	if td == nil {
		return "", ""
	}
	for _, tr := range td.NameTranslations {
		if tr.IsAlias || strings.TrimSpace(tr.Name) == "" {
			continue
		}
		if tr.IsPrimary {
			return tr.Name, tr.Language
		}
		if name == "" {
			name, language = tr.Name, tr.Language
		}
	}
	return name, language
}

// Keep TVDB's language code until selection is complete. The host's ISO 639-1
// code alone cannot distinguish pt from por or zhtw from zho.
type tvdbText struct {
	value, language string
}

// A regional 404 can leave either field missing. Only ask the base endpoint
// for a fallback if a title or overview in the same language is still needed.
func (title *tvdbText) fetchTranslation(
	ctx context.Context, id int, lang string, overview *tvdbText,
	fetch func(context.Context, int, string) (*TranslationRecord, error),
) error {
	code := tvdbRegionalLanguage(lang)
	base := toLang3(lang)
	if code == "" {
		code = base
	}
	tr, err := fetch(ctx, id, code)
	if errors.Is(err, errTVDBNotFound) && code != base && (!title.sameLanguage(lang) || !overview.sameLanguage(lang)) {
		code = base
		tr, err = fetch(ctx, id, code)
	}
	if err != nil || tr == nil {
		return err
	}
	title.consider(lang, tr.Name, tr.Language)
	if strings.TrimSpace(tr.Overview) != "" {
		if strings.TrimSpace(tr.Language) != "" {
			code = tr.Language
		}
		// An unsupported request can route to English. Keep that fallback
		// with its actual language unless we already have the requested one.
		if !overview.sameLanguage(lang) {
			*overview = tvdbText{tr.Overview, code}
		} else {
			overview.consider(lang, tr.Overview, code)
		}
	}
	return nil
}

func (t tvdbText) baseLanguage() string {
	if strings.EqualFold(strings.TrimSpace(t.language), "zhtw") {
		return "zh"
	}
	return toLang1(t.language)
}

func (t tvdbText) sameLanguage(lang string) bool {
	return strings.TrimSpace(t.value) != "" && languageMatches(lang, t.baseLanguage())
}

func (t tvdbText) matches(lang string) bool {
	if regional := tvdbRegionalLanguage(lang); regional != "" {
		return strings.TrimSpace(t.value) != "" &&
			(strings.EqualFold(strings.TrimSpace(t.language), regional) || tvdbRegionalLanguage(t.language) == regional)
	}
	return t.sameLanguage(lang)
}

// For native titles, check a foreign overview or an explicit regional
// preference without adding an extra request for every missing overview.
func (t tvdbText) needsLookup(lang string) bool {
	return (t.value != "" || tvdbRegionalLanguage(lang) != "") && !t.matches(lang)
}

// Keep text in another region of the same language as a fallback, but
// let the dedicated endpoint supply the requested variant when available.
func (t *tvdbText) consider(lang, value, language string) {
	candidate := tvdbText{value, language}
	if !candidate.sameLanguage(lang) || t.matches(lang) {
		return
	}
	if candidate.matches(lang) || !t.sameLanguage(lang) {
		*t = candidate
	}
}

func (t *tvdbText) selectEmbeddedTitle(td *TranslationData, lang string) {
	if td == nil {
		return
	}
	for _, tr := range td.NameTranslations {
		if tr.IsAlias {
			continue
		}
		t.consider(lang, tr.Name, tr.Language)
		if t.matches(lang) {
			return
		}
	}
}

// Prefer the requested region, then the same language, then the primary or
// first nonempty overview.
func findTranslationOverview(td *TranslationData, lang string) tvdbText {
	if td == nil {
		return tvdbText{}
	}
	var same, primary, first tvdbText
	for _, tr := range td.OverviewTranslations {
		if strings.TrimSpace(tr.Overview) == "" {
			continue
		}
		candidate := tvdbText{tr.Overview, tr.Language}
		if candidate.matches(lang) {
			return candidate
		}
		if same.value == "" && candidate.sameLanguage(lang) {
			same = candidate
		}
		if primary.value == "" && tr.IsPrimary {
			primary = candidate
		}
		if first.value == "" {
			first = candidate
		}
	}
	if same.value != "" {
		return same
	}
	if primary.value != "" {
		return primary
	}
	return first
}

func findContentRating(ratings []ContentRating) string {
	if len(ratings) == 0 {
		return ""
	}
	for _, r := range ratings {
		if r.Country == "usa" {
			return r.Name
		}
	}
	return ratings[0].Name
}

func convertCharacters(chars []Character) []models.ItemPerson {
	var people []models.ItemPerson
	castCount := 0
	for _, ch := range chars {
		var kind models.PersonKind
		switch ch.PeopleType {
		case "Actor":
			if castCount >= maxCast {
				continue
			}
			kind = models.PersonKindActor
			castCount++
		case "Guest Star":
			if castCount >= maxCast {
				continue
			}
			kind = models.PersonKindGuestStar
			castCount++
		case "Director":
			kind = models.PersonKindDirector
		case "Writer":
			kind = models.PersonKindWriter
		case "Producer":
			kind = models.PersonKindProducer
		default:
			continue
		}
		people = append(people, models.ItemPerson{
			Person: models.Person{
				Name:      ch.PersonName,
				TvdbID:    strconv.Itoa(ch.PeopleID),
				PhotoPath: ch.PersonImgURL,
			},
			Kind:      kind,
			Character: ch.Name,
			SortOrder: ch.Sort,
		})
	}
	return people
}

func fillRemoteIDs(ids map[string]string, remoteIDs []RemoteID) {
	fillRemoteIDsWithIMDbPrefix(ids, remoteIDs, "tt")
}

func fillPersonRemoteIDs(ids map[string]string, remoteIDs []RemoteID) {
	fillRemoteIDsWithIMDbPrefix(ids, remoteIDs, "nm")
}

func fillRemoteIDsWithIMDbPrefix(ids map[string]string, remoteIDs []RemoteID, imdbPrefix string) {
	for _, r := range remoteIDs {
		provider := remoteIDProvider(r)
		id, ok := canonicalRemoteProviderID(provider, r.ID, imdbPrefix)
		if !ok {
			continue
		}
		switch provider {
		case "imdb":
			if ids["imdb"] == "" {
				ids["imdb"] = id
			}
		case "tmdb":
			if ids["tmdb"] == "" {
				ids["tmdb"] = id
			}
		}
	}
}

func canonicalRemoteProviderID(provider, value, imdbPrefix string) (string, bool) {
	value = strings.TrimSpace(value)
	switch provider {
	case "tmdb":
		id, err := strconv.Atoi(value)
		if err != nil || id <= 0 {
			return "", false
		}
		return strconv.Itoa(id), true
	case "imdb":
		value = strings.ToLower(value)
		if len(value) < 9 || len(value) > 12 || value[:2] != imdbPrefix {
			return "", false
		}
		digits := value[2:]
		if len(digits) < 7 || len(digits) > 10 {
			return "", false
		}
		id, err := strconv.ParseUint(digits, 10, 64)
		if err != nil || id == 0 {
			return "", false
		}
		return value, true
	default:
		return "", false
	}
}

func remoteIDProvider(r RemoteID) string {
	switch r.Type {
	case 2:
		return "imdb"
	case 12:
		return "tmdb"
	}

	switch normalizeRemoteIDSourceName(r.SourceName) {
	case "imdb", "imdbcom":
		return "imdb"
	case "tmdb", "themoviedb", "themoviedbcom", "themoviedatabase":
		return "tmdb"
	default:
		return ""
	}
}

func normalizeRemoteIDSourceName(source string) string {
	source = strings.ToLower(strings.TrimSpace(source))
	replacer := strings.NewReplacer(" ", "", ".", "", "-", "", "_", "")
	return replacer.Replace(source)
}

func (p *Provider) findPersonByRemoteID(ctx context.Context, remoteID string) (int, error) {
	results, err := p.client.SearchByRemoteID(ctx, remoteID)
	if err != nil {
		return 0, err
	}
	for _, r := range results {
		if r.People != nil {
			return r.People.ID, nil
		}
	}
	return 0, nil
}

const seasonPosterArtworkTypeID = 7

func artworkTypeToImageType(artType int) (metadata.ImageType, bool) {
	switch artType {
	case 2:
		return metadata.ImagePoster, true
	case 3:
		return metadata.ImageBackdrop, true
	// ClearLogo is the title-only logo (23 series, 25 movie). ClearArt (22
	// series, 24 movie) is a 16:9 character composite, so it is not a logo.
	case 23, 25:
		return metadata.ImageLogo, true
	default:
		return 0, false
	}
}

func isOfficialSeason(season SeasonBaseRecord) bool {
	return season.Type.ID == officialSeasonTypeID
}

// isSeasonPoster rejects season artwork that is not portrait poster art.
func isSeasonPoster(artwork ArtworkRecord) bool {
	if artwork.Type != seasonPosterArtworkTypeID {
		return false
	}
	return artwork.Width <= 0 || artwork.Height <= 0 || artwork.Height > artwork.Width
}

// Season poster tiers follow the host's series poster order: the requested
// language, English, any other poster with text, then textless art.
const (
	seasonPosterRequestedLanguage = iota
	seasonPosterEnglish
	seasonPosterOtherText
	seasonPosterTextless
)

func seasonPosterTier(artwork ArtworkRecord, language string) int {
	hasText := strings.TrimSpace(artwork.Language) != ""
	if artwork.IncludesText != nil {
		hasText = *artwork.IncludesText
	}
	switch {
	case !hasText:
		return seasonPosterTextless
	case languageMatches(language, artwork.Language):
		return seasonPosterRequestedLanguage
	case languageMatches("en", artwork.Language):
		return seasonPosterEnglish
	default:
		return seasonPosterOtherText
	}
}

// seasonPosterPath picks a season's poster from its artwork. TVDB sometimes
// marks a low-scored poster in an unrelated language, or a banner, as the
// season's primary image, so the primary wins only within its language tier;
// otherwise the highest-scored poster in the best tier wins. A primary missing
// from the artwork list is usually a background, so it is used only when the
// season has no poster; a listed primary that is not a poster is never used.
func seasonPosterPath(artworks []ArtworkRecord, primaryURL, language string) string {
	primaryURL = strings.TrimSpace(primaryURL)
	bestURL, bestTier, bestScore := "", 0, 0
	consider := func(url string, tier, score int) {
		if bestURL != "" {
			if tier > bestTier {
				return
			}
			if tier == bestTier && (bestURL == primaryURL || (url != primaryURL && score <= bestScore)) {
				return
			}
		}
		bestURL, bestTier, bestScore = url, tier, score
	}

	primaryListed := false
	for _, artwork := range artworks {
		if artwork.Image == primaryURL {
			primaryListed = true
		}
		if artwork.Image != "" && isSeasonPoster(artwork) {
			consider(artwork.Image, seasonPosterTier(artwork, language), artwork.Score)
		}
	}
	if bestURL == "" && !primaryListed {
		return primaryURL
	}
	return bestURL
}

// ensurePrimaryImage can either boost a canonical primary above all provider
// scores or keep the provider's reported artwork scores intact. Season posters
// use the latter because a missing primary has an unknown score.
func ensurePrimaryImage(
	images []metadata.RemoteImage,
	imageType metadata.ImageType,
	primaryURL, language string,
	boostRating bool,
) []metadata.RemoteImage {
	primaryURL = strings.TrimSpace(primaryURL)
	if primaryURL == "" {
		return images
	}

	bestRating := 0.0
	primaryIdx := -1
	for i, img := range images {
		if img.Type != imageType {
			continue
		}
		if img.Rating > bestRating {
			bestRating = img.Rating
		}
		if img.URL == primaryURL {
			if primaryIdx == -1 || boostRating {
				primaryIdx = i
			}
		}
	}

	if primaryIdx >= 0 {
		if boostRating {
			images[primaryIdx].Rating = bestRating + 1
		}
		if images[primaryIdx].Language == "" && language != "" {
			images[primaryIdx].Language = language
		}
		return images
	}

	primary := metadata.RemoteImage{
		URL:      primaryURL,
		Type:     imageType,
		Language: language,
	}
	if boostRating {
		primary.Rating = bestRating + 1
	}
	return append(images, primary)
}

func findBiography(biographies []Biography, requestedLanguage string) string {
	if len(biographies) == 0 {
		return ""
	}
	if bio := findBiographyByLanguage(biographies, requestedLanguage); bio != "" {
		return bio
	}
	if bio := findBiographyByLanguage(biographies, "eng"); bio != "" {
		return bio
	}
	if bio := findBiographyByLanguage(biographies, "en"); bio != "" {
		return bio
	}
	return biographies[0].Biography
}

func findBiographyByLanguage(biographies []Biography, requestedLanguage string) string {
	for _, biography := range biographies {
		if biography.Biography == "" {
			continue
		}
		if languageMatches(requestedLanguage, biography.Language) {
			return biography.Biography
		}
	}
	return ""
}

func languageMatches(requested, candidate string) bool {
	req := normalizeLanguageTag(requested)
	got := normalizeLanguageTag(candidate)
	if req == "" || got == "" {
		return false
	}
	if req == got {
		return true
	}
	return toLang1(req) == toLang1(got)
}

func normalizeLanguageTag(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if idx := strings.IndexAny(value, "-_"); idx >= 0 {
		value = value[:idx]
	}
	return value
}

func normalizeDate(value string) string {
	value = strings.TrimSpace(value)
	if len(value) >= 10 && value[4] == '-' && value[7] == '-' {
		return value[:10]
	}
	return value
}
