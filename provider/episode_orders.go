package provider

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-plugin-tvdb/metadata"
)

// ErrUnknownEpisodeOrder reports an ordering the series has no seasons for.
var ErrUnknownEpisodeOrder = errors.New("tvdb: unknown episode order")

// ListEpisodeOrders returns one order per TVDB season type the series has
// regular seasons in. The order ID is the season-type slug TVDB uses in
// /series/{id}/episodes/{season-type}. A season type listed in seasonTypes
// without a regular season is left out: it would serve no regular episodes.
func (p *Provider) ListEpisodeOrders(ctx context.Context, req metadata.EpisodeOrdersRequest) ([]metadata.EpisodeOrder, error) {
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

	type found struct {
		typeID int
		order  metadata.EpisodeOrder
		// regular holds the season numbers above 0. TVDB can hold two
		// records with the same number, so the count goes by number.
		regular map[int]bool
	}
	bySlug := make(map[string]*found)
	for _, season := range series.Seasons {
		slug := seasonTypeSlug(season.Type, series.SeasonTypes)
		if slug == "" {
			continue
		}
		entry, ok := bySlug[slug]
		if !ok {
			entry = &found{typeID: season.Type.ID, regular: make(map[int]bool), order: metadata.EpisodeOrder{
				ID:        slug,
				Name:      seasonTypeName(season.Type, series.SeasonTypes, slug),
				Kind:      episodeOrderKind(slug),
				IsDefault: slug == officialSeasonType,
			}}
			bySlug[slug] = entry
		}
		if season.Number > 0 {
			entry.regular[season.Number] = true
		}
	}

	entries := make([]*found, 0, len(bySlug))
	for _, entry := range bySlug {
		entry.order.SeasonCount = len(entry.regular)
		if entry.order.SeasonCount == 0 && !entry.order.IsDefault {
			continue
		}
		entries = append(entries, entry)
	}
	// The default order first, then TVDB's season-type order.
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].order.IsDefault != entries[j].order.IsDefault {
			return entries[i].order.IsDefault
		}
		if entries[i].typeID != entries[j].typeID {
			return entries[i].typeID < entries[j].typeID
		}
		return entries[i].order.ID < entries[j].order.ID
	})
	orders := make([]metadata.EpisodeOrder, len(entries))
	for i, entry := range entries {
		orders[i] = entry.order
	}
	return orders, nil
}

// episodeOrderSeasonType returns the TVDB season type that serves ordering,
// and whether that order takes its Specials from the aired order (see
// orderingSeasons). The empty ordering and "official" are the aired order and
// need no lookup; any other ordering must be a season type the series has
// regular seasons in.
func (p *Provider) episodeOrderSeasonType(ctx context.Context, seriesID int, ordering string) (string, bool, error) {
	if ordering == "" || ordering == officialSeasonType {
		return officialSeasonType, false, nil
	}
	series, err := p.client.GetSeriesExtended(ctx, seriesID)
	if err != nil {
		return "", false, err
	}
	seasonType, _, airedSpecials, err := orderingSeasons(series, seriesID, ordering)
	return seasonType, airedSpecials, err
}

// orderingSeasons returns the season type that serves ordering and the
// seasons it lists. The empty ordering is the aired order; any other ordering
// must have a regular season. TVDB's absolute order, and some DVD orders,
// have no season 0, so the aired order's Specials season stands in for it
// (airedSpecials): without it a series in that order would lose its Specials.
// An order with a season 0 of its own keeps only the specials it lists there;
// adding the aired ones could put two specials on one number.
func orderingSeasons(series *SeriesExtendedRecord, seriesID int, ordering string) (seasonType string, seasons []SeasonBaseRecord, airedSpecials bool, err error) {
	if ordering == "" || ordering == officialSeasonType {
		return officialSeasonType, seasonsOfType(series, officialSeasonType), false, nil
	}
	seasons = seasonsOfType(series, ordering)
	hasRegular, hasSpecials := false, false
	for _, season := range seasons {
		hasRegular = hasRegular || season.Number > 0
		hasSpecials = hasSpecials || season.Number == 0
	}
	if !hasRegular {
		return "", nil, false, fmt.Errorf("%w %q for series %d", ErrUnknownEpisodeOrder, ordering, seriesID)
	}
	if !hasSpecials {
		for _, season := range seasonsOfType(series, officialSeasonType) {
			if season.Number == 0 {
				seasons = append(seasons, season)
				airedSpecials = true
			}
		}
	}
	return ordering, seasons, airedSpecials, nil
}

// placedEpisodeIDs returns the IDs of the episodes seasonType places in a
// regular season. An aired special not among them keeps its aired place when
// the order borrows the aired Specials season: Bleach's DVD volumes, for one,
// place every special, and SG-1's absolute order two of them.
func (p *Provider) placedEpisodeIDs(ctx context.Context, seriesID int, seasonType string) (map[int]bool, error) {
	ordered, err := p.client.getAllSeriesEpisodes(ctx, seriesID, seasonType, "")
	if err != nil {
		return nil, err
	}
	placed := make(map[int]bool, len(ordered.episodes))
	for _, ep := range ordered.episodes {
		if ep.SeasonNumber > 0 {
			placed[ep.ID] = true
		}
	}
	return placed, nil
}

// seasonsOfType returns the series' seasons in the given season type, one per
// season number. TVDB can hold two records for one season; the lowest ID
// wins, as in seasonGalleryImages.
func seasonsOfType(series *SeriesExtendedRecord, slug string) []SeasonBaseRecord {
	var seasons []SeasonBaseRecord
	indexByNumber := make(map[int]int)
	for _, season := range series.Seasons {
		if seasonTypeSlug(season.Type, series.SeasonTypes) != slug {
			continue
		}
		if i, ok := indexByNumber[season.Number]; ok {
			if season.ID < seasons[i].ID {
				seasons[i] = season
			}
			continue
		}
		indexByNumber[season.Number] = len(seasons)
		seasons = append(seasons, season)
	}
	return seasons
}

// seasonTypeSlug returns the season type's TVDB slug ("official", "dvd", ...).
// A season record without the slug takes it from the series' seasonTypes by
// ID. Only type 1 is the official (aired) order, as isOfficialSeason has it:
// another type that calls itself "official" gets no slug, so it can neither
// join nor replace an aired season.
func seasonTypeSlug(seasonType SeasonType, known []SeasonType) string {
	if seasonType.ID == officialSeasonTypeID {
		return officialSeasonType
	}
	slug := seasonType.Type
	if slug == "" {
		for _, candidate := range known {
			if candidate.ID == seasonType.ID && candidate.Type != "" {
				slug = candidate.Type
				break
			}
		}
	}
	if slug == officialSeasonType {
		return ""
	}
	return slug
}

// seasonTypeName names a season type: the series' own name for it
// (alternateName, such as "Netflix Order") when it has one, else TVDB's
// generic name, else the slug. Either can be on the season record or only in
// the series' seasonTypes.
func seasonTypeName(seasonType SeasonType, known []SeasonType, slug string) string {
	candidates := []SeasonType{seasonType}
	for _, candidate := range known {
		if candidate.ID == seasonType.ID {
			candidates = append(candidates, candidate)
		}
	}
	for _, candidate := range candidates {
		if candidate.AlternateName != nil && strings.TrimSpace(*candidate.AlternateName) != "" {
			return strings.TrimSpace(*candidate.AlternateName)
		}
	}
	for _, candidate := range candidates {
		if candidate.Name != "" {
			return candidate.Name
		}
	}
	return slug
}

// episodeOrderKind maps a TVDB season-type slug to the SDK's order kind.
func episodeOrderKind(slug string) string {
	switch slug {
	case officialSeasonType:
		return "aired"
	case "dvd", "altdvd":
		return "dvd"
	case "absolute":
		return "absolute"
	default:
		return "alternate"
	}
}
