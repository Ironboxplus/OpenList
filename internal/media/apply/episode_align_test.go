package apply

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/media/identify"
	"github.com/OpenListTeam/OpenList/v4/internal/media/scraper"
)

func tmdbSeasonServer(t *testing.T, showID int, seasons map[int][]scraper.EpisodeInfo) *scraper.Set {
	t.Helper()
	prefix := fmt.Sprintf("/3/tv/%d/season/", showID)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, prefix) {
			http.NotFound(w, r)
			return
		}
		sn, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, prefix))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		eps, ok := seasons[sn]
		if !ok {
			http.NotFound(w, r)
			return
		}
		type epJSON struct {
			SeasonNumber  int    `json:"season_number"`
			EpisodeNumber int    `json:"episode_number"`
			Name          string `json:"name"`
		}
		payload := struct {
			Episodes []epJSON `json:"episodes"`
		}{}
		for _, e := range eps {
			payload.Episodes = append(payload.Episodes, epJSON{
				SeasonNumber:  e.Season,
				EpisodeNumber: e.Episode,
				Name:          e.Title,
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(payload)
	}))
	t.Cleanup(srv.Close)
	set, err := scraper.NewSet(scraper.Config{
		TMDBToken:  "test-token",
		BaseURLs:   map[string]string{"tmdb": srv.URL + "/3"},
		RatePerSec: map[string]float64{"tmdb": 1000},
	})
	if err != nil {
		t.Fatal(err)
	}
	return set
}

// Real library layout of Anime/JOJO合集: 6 parts labeled S01..S06 (9+17+48+39+39+38 = 190 eps),
// whereas TMDB tv/45790 merges Part 1 (9) + Part 2 (17) into Season 1 (26 eps),
// shifting Parts 3..6 to TMDB Seasons 2..5 (and Season 6 = Steel Ball Run).
func TestMapEpisodesAlignsSplitAndShiftedSeasonsLikeJOJO(t *testing.T) {
	parts := []struct {
		dir    string
		season int
		count  int
	}{
		{"Jojo No Kimyou Na Bouken S01 Phantom Blood", 1, 9},
		{"Jojo No Kimyou Na Bouken S02 Battle Tendency", 2, 17},
		{"Jojo No Kimyou Na Bouken S03 Stardust Crusaders", 3, 48},
		{"Jojo No Kimyou Na Bouken S04 Diamond Wa Kudakenai", 4, 39},
		{"Jojo No Kimyou Na Bouken S05 Golden Wind", 5, 39},
		{"Jojo No Kimyou Na Bouken S06 Stone Ocean", 6, 38},
	}
	tree := map[string][]identify.Entry{}
	var rootEntries []identify.Entry
	for _, p := range parts {
		rootEntries = append(rootEntries, identify.Entry{Name: p.dir, IsDir: true})
		var kids []identify.Entry
		for ep := 1; ep <= p.count; ep++ {
			kids = append(kids, identify.Entry{
				Name: fmt.Sprintf("JoJo S%02dE%02d.mkv", p.season, ep),
				Size: 100 << 20,
			})
		}
		tree["/Anime/JOJO合集/"+p.dir] = kids
	}
	tree["/Anime/JOJO合集"] = rootEntries

	seasons := map[int][]scraper.EpisodeInfo{}
	for _, s := range []struct {
		season int
		tag    string
		count  int
	}{
		{1, "PB+BT", 26},
		{2, "SC", 48},
		{3, "DIU", 39},
		{4, "GW", 39},
		{5, "SO", 38},
		{6, "SBR", 1},
	} {
		for ep := 1; ep <= s.count; ep++ {
			seasons[s.season] = append(seasons[s.season], scraper.EpisodeInfo{
				Season:  s.season,
				Episode: ep,
				Title:   fmt.Sprintf("TMDB-%s-S%02dE%02d", s.tag, s.season, ep),
			})
		}
	}

	o := &Orchestrator{
		Lister:    &fakeLister{tree: tree},
		Providers: tmdbSeasonServer(t, 45790, seasons),
	}
	tg := &scraper.ScrapeTarget{
		Kind:        "tv",
		ExternalIDs: map[string]string{scraper.ProviderTMDB: "tv/45790"},
		Seasons:     []int{1, 2, 3, 4, 5, 6},
	}
	var warns []string
	got, err := o.mapEpisodes(context.Background(), "/Anime/JOJO合集", tg, &warns)
	if err != nil {
		t.Fatalf("mapEpisodes: %v", err)
	}
	if len(got) != 190 {
		t.Fatalf("mapped %d episodes, want 190", len(got))
	}
	byLocal := map[[2]int]string{}
	for _, e := range got {
		byLocal[[2]int{e.Season, e.Episode}] = e.Title
	}
	checks := []struct {
		local [2]int
		want  string
	}{
		{[2]int{1, 1}, "TMDB-PB+BT-S01E01"},
		{[2]int{1, 9}, "TMDB-PB+BT-S01E09"},
		{[2]int{2, 1}, "TMDB-PB+BT-S01E10"},  // Battle Tendency Ep 1 = TMDB S01E10 (NOT Stardust Crusaders S02E01!)
		{[2]int{2, 17}, "TMDB-PB+BT-S01E26"}, // Battle Tendency Ep 17 = TMDB S01E26
		{[2]int{3, 1}, "TMDB-SC-S02E01"},     // Stardust Crusaders Ep 1 = TMDB S02E01
		{[2]int{3, 48}, "TMDB-SC-S02E48"},
		{[2]int{4, 1}, "TMDB-DIU-S03E01"}, // Diamond is Unbreakable Ep 1 = TMDB S03E01
		{[2]int{4, 39}, "TMDB-DIU-S03E39"},
		{[2]int{5, 1}, "TMDB-GW-S04E01"}, // Golden Wind Ep 1 = TMDB S04E01
		{[2]int{5, 39}, "TMDB-GW-S04E39"},
		{[2]int{6, 1}, "TMDB-SO-S05E01"},  // Stone Ocean Ep 1 = TMDB S05E01 (NOT SBR S06E01!)
		{[2]int{6, 38}, "TMDB-SO-S05E38"}, // Stone Ocean Ep 38 = TMDB S05E38 (NOT empty!)
	}
	for _, c := range checks {
		if title := byLocal[c.local]; title != c.want {
			t.Errorf("local S%02dE%02d got title %q, want %q", c.local[0], c.local[1], title, c.want)
		}
	}
}

// Normal shows (including partially downloaded seasons) must keep direct (S, E)
// matching untouched.
func TestMapEpisodesKeepsDirectMatchForNormalAndPartialShows(t *testing.T) {
	tree := map[string][]identify.Entry{
		"/Anime/Normal": {
			{Name: "Season 1", IsDir: true},
			{Name: "Season 2", IsDir: true},
		},
		"/Anime/Normal/Season 1": {
			{Name: "Show.S01E01.mkv", Size: 10},
			{Name: "Show.S01E02.mkv", Size: 10},
		},
		"/Anime/Normal/Season 2": {
			{Name: "Show.S02E01.mkv", Size: 10},
			{Name: "Show.S02E03.mkv", Size: 10},
		},
	}
	seasons := map[int][]scraper.EpisodeInfo{
		1: {{Season: 1, Episode: 1, Title: "S1E1"}, {Season: 1, Episode: 2, Title: "S1E2"}, {Season: 1, Episode: 3, Title: "S1E3"}},
		2: {{Season: 2, Episode: 1, Title: "S2E1"}, {Season: 2, Episode: 2, Title: "S2E2"}, {Season: 2, Episode: 3, Title: "S2E3"}},
	}
	o := &Orchestrator{
		Lister:    &fakeLister{tree: tree},
		Providers: tmdbSeasonServer(t, 9999, seasons),
	}
	tg := &scraper.ScrapeTarget{
		Kind:        "tv",
		ExternalIDs: map[string]string{scraper.ProviderTMDB: "tv/9999"},
		Seasons:     []int{1, 2},
	}
	var warns []string
	got, err := o.mapEpisodes(context.Background(), "/Anime/Normal", tg, &warns)
	if err != nil {
		t.Fatal(err)
	}
	byLocal := map[[2]int]string{}
	for _, e := range got {
		byLocal[[2]int{e.Season, e.Episode}] = e.Title
	}
	for k, want := range map[[2]int]string{
		{1, 1}: "S1E1",
		{1, 2}: "S1E2",
		{2, 1}: "S2E1",
		{2, 3}: "S2E3",
	} {
		if byLocal[k] != want {
			t.Errorf("local %v = %q, want %q", k, byLocal[k], want)
		}
	}
}

func TestBuildEpisodeLookupMergedSeasonsAndStandalone(t *testing.T) {
	// Local merges 2 TMDB seasons into S01 (24 eps) and shifts S02 (12 eps) -> TMDB S03 (12 eps).
	var prov []scraper.EpisodeInfo
	for e := 1; e <= 12; e++ {
		prov = append(prov, scraper.EpisodeInfo{Season: 1, Episode: e, Title: fmt.Sprintf("P-S1E%02d", e)})
		prov = append(prov, scraper.EpisodeInfo{Season: 2, Episode: e, Title: fmt.Sprintf("P-S2E%02d", e)})
		prov = append(prov, scraper.EpisodeInfo{Season: 3, Episode: e, Title: fmt.Sprintf("P-S3E%02d", e)})
	}
	var local [][2]int
	for e := 1; e <= 24; e++ {
		local = append(local, [2]int{1, e})
	}
	for e := 1; e <= 12; e++ {
		local = append(local, [2]int{2, e})
	}
	lk := buildEpisodeLookup(local, prov)
	if lk[[2]int{1, 1}].Title != "P-S1E01" || lk[[2]int{1, 13}].Title != "P-S2E01" || lk[[2]int{2, 12}].Title != "P-S3E12" {
		t.Fatalf("merged season alignment wrong: S1E1=%q S1E13=%q S2E12=%q", lk[[2]int{1, 1}].Title, lk[[2]int{1, 13}].Title, lk[[2]int{2, 12}].Title)
	}

	// Standalone single-season file (e.g. Steel Ball Run S06E01) must stay direct.
	single := buildEpisodeLookup([][2]int{{6, 1}}, []scraper.EpisodeInfo{
		{Season: 1, Episode: 1, Title: "PB-1"},
		{Season: 6, Episode: 1, Title: "SBR-1"},
	})
	if single[[2]int{6, 1}].Title != "SBR-1" {
		t.Fatalf("standalone S06E01 got %q, want SBR-1", single[[2]int{6, 1}].Title)
	}

	// Non-contiguous local seasons (missing middle season S03) must NOT shift S04 onto TMDB S02.
	var nonContigProv []scraper.EpisodeInfo
	for e := 1; e <= 26; e++ {
		nonContigProv = append(nonContigProv, scraper.EpisodeInfo{Season: 1, Episode: e, Title: fmt.Sprintf("T-S1E%02d", e)})
	}
	for e := 1; e <= 48; e++ {
		nonContigProv = append(nonContigProv, scraper.EpisodeInfo{Season: 2, Episode: e, Title: fmt.Sprintf("T-S2E%02d", e)})
	}
	for e := 1; e <= 39; e++ {
		nonContigProv = append(nonContigProv, scraper.EpisodeInfo{Season: 3, Episode: e, Title: fmt.Sprintf("T-S3E%02d", e)})
		nonContigProv = append(nonContigProv, scraper.EpisodeInfo{Season: 4, Episode: e, Title: fmt.Sprintf("T-S4E%02d", e)})
	}
	var nonContigLocal [][2]int
	for e := 1; e <= 9; e++ {
		nonContigLocal = append(nonContigLocal, [2]int{1, e})
	}
	for e := 1; e <= 17; e++ {
		nonContigLocal = append(nonContigLocal, [2]int{2, e})
	}
	for e := 1; e <= 40; e++ {
		nonContigLocal = append(nonContigLocal, [2]int{4, e})
	}
	nc := buildEpisodeLookup(nonContigLocal, nonContigProv)
	if nc[[2]int{4, 1}].Title != "T-S4E01" {
		t.Fatalf("non-contiguous local S04E01 got %q, want direct T-S4E01 (must not mislabel as S02)", nc[[2]int{4, 1}].Title)
	}
}
