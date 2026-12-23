package apply

import (
	"sort"

	"github.com/OpenListTeam/OpenList/v4/internal/media/scraper"
)

// buildEpisodeLookup pairs local (season, episode) keys with provider episode
// metadata. For normal/partial shows, specials (season 0), and single-season
// items it returns direct (season, episode) lookup unchanged.
//
// When a multi-season show's local season folders split or merge provider
// seasons (for example, local S01=9 eps + S02=17 eps where TMDB merges them
// into S01=26 eps and shifts S03..S06 to TMDB S02..S05), it computes a
// monotonic contiguous partition matching local regular seasons to provider
// regular seasons and adopts it only when non-final group boundaries match
// exactly and total matched episodes strictly exceed direct matching.
func buildEpisodeLookup(localKeys [][2]int, info []scraper.EpisodeInfo) map[[2]int]scraper.EpisodeInfo {
	direct := make(map[[2]int]scraper.EpisodeInfo, len(info))
	for _, e := range info {
		direct[[2]int{e.Season, e.Episode}] = e
	}
	if len(localKeys) == 0 || len(info) == 0 {
		return direct
	}

	localMax := map[int]int{}
	localUnique := map[[2]int]struct{}{}
	for _, k := range localKeys {
		if k[0] < 1 || k[1] < 1 {
			continue
		}
		localUnique[k] = struct{}{}
		if k[1] > localMax[k[0]] {
			localMax[k[0]] = k[1]
		}
	}
	if len(localMax) < 2 {
		return direct
	}

	provEps := map[int][]scraper.EpisodeInfo{}
	provMax := map[int]int{}
	provSeen := map[[2]int]struct{}{}
	for _, e := range info {
		if e.Season < 1 || e.Episode < 1 {
			continue
		}
		k := [2]int{e.Season, e.Episode}
		if _, dup := provSeen[k]; dup {
			continue
		}
		provSeen[k] = struct{}{}
		provEps[e.Season] = append(provEps[e.Season], e)
		if e.Episode > provMax[e.Season] {
			provMax[e.Season] = e.Episode
		}
	}
	if len(provEps) == 0 {
		return direct
	}

	localSeasons := sortedKeys(localMax)
	provSeasons := sortedKeys(provEps)
	for _, ps := range provSeasons {
		sort.Slice(provEps[ps], func(i, j int) bool {
			return provEps[ps][i].Episode < provEps[ps][j].Episode
		})
	}

	// If every local regular season already exists in provider metadata and all
	// its episodes fit within that provider season's range, keep direct matching.
	allFitDirect := true
	directHits := 0
	for k := range localUnique {
		if _, ok := direct[k]; ok {
			directHits++
		}
	}
	for _, ls := range localSeasons {
		if pm, ok := provMax[ls]; !ok || localMax[ls] > pm {
			allFitDirect = false
			break
		}
	}
	if allFitDirect {
		return direct
	}

	aligned, alignedHits, ok := alignRegularSeasons(localSeasons, localMax, localUnique, provSeasons, provEps, direct)
	if !ok || alignedHits <= directHits {
		return direct
	}

	out := make(map[[2]int]scraper.EpisodeInfo, len(direct)+len(aligned))
	for k, v := range direct {
		if k[0] == 0 {
			out[k] = v
		}
	}
	for k, v := range aligned {
		out[k] = v
	}
	return out
}

type alignEdge struct {
	prevI int
	prevJ int
	exact bool
}

func alignRegularSeasons(
	localSeasons []int,
	localMax map[int]int,
	localUnique map[[2]int]struct{},
	provSeasons []int,
	provEps map[int][]scraper.EpisodeInfo,
	direct map[[2]int]scraper.EpisodeInfo,
) (map[[2]int]scraper.EpisodeInfo, int, bool) {
	// Require contiguous seasons 1..L and 1..P so missing middle seasons
	// (e.g. local S01, S02, S04 without S03) or partial mid-series folders
	// are never shifted onto the wrong provider season.
	for i, s := range localSeasons {
		if s != i+1 {
			return nil, 0, false
		}
	}
	for j, s := range provSeasons {
		if s != j+1 {
			return nil, 0, false
		}
	}

	L := len(localSeasons)
	P := len(provSeasons)

	provSpan := make([]int, P)
	for j, ps := range provSeasons {
		provSpan[j] = len(provEps[ps])
	}
	localSpan := make([]int, L)
	for i, ls := range localSeasons {
		localSpan[i] = localMax[ls]
	}

	const negInf = -1
	score := make([][]int, L+1)
	parent := make([][]alignEdge, L+1)
	for i := 0; i <= L; i++ {
		score[i] = make([]int, P+1)
		parent[i] = make([]alignEdge, P+1)
		for j := 0; j <= P; j++ {
			score[i][j] = negInf
		}
	}
	score[0][0] = 0

	relax := func(i, j, ni, nj int, exact bool) {
		if score[i][j] == negInf {
			return
		}
		delta := 100
		if exact {
			delta += 1000
		}
		if ni-i == 1 && nj-j == 1 {
			delta += 10
		}
		cand := score[i][j] + delta
		if cand > score[ni][nj] {
			score[ni][nj] = cand
			parent[ni][nj] = alignEdge{prevI: i, prevJ: j, exact: exact}
		}
	}

	for i := 0; i < L; i++ {
		for j := 0; j < P; j++ {
			if score[i][j] == negInf {
				continue
			}
			// 1) K local seasons -> 1 provider season (split seasons, including 1:1).
			lSum := 0
			for ni := i + 1; ni <= L; ni++ {
				lSum += localSpan[ni-1]
				if lSum == provSpan[j] {
					relax(i, j, ni, j+1, true)
					break
				}
				if lSum < provSpan[j] {
					if ni == L {
						relax(i, j, ni, j+1, false)
					}
					continue
				}
				break
			}
			// 2) 1 local season -> M provider seasons (M >= 2, merged local season).
			pSum := provSpan[j]
			for nj := j + 2; nj <= P; nj++ {
				pSum += provSpan[nj-1]
				if localSpan[i] == pSum {
					relax(i, j, i+1, nj, true)
					break
				}
				if localSpan[i] < pSum {
					if i+1 == L {
						relax(i, j, i+1, nj, false)
					}
					break
				}
			}
		}
	}

	bestJ := -1
	bestScore := negInf
	for j := 1; j <= P; j++ {
		if score[L][j] > bestScore {
			bestScore = score[L][j]
			bestJ = j
		}
	}
	if bestJ < 0 {
		return nil, 0, false
	}

	type group struct{ i0, i1, j0, j1 int }
	var groups []group
	ci, cj := L, bestJ
	for ci > 0 || cj > 0 {
		e := parent[ci][cj]
		groups = append(groups, group{i0: e.prevI, i1: ci, j0: e.prevJ, j1: cj})
		ci, cj = e.prevI, e.prevJ
	}
	for l, r := 0, len(groups)-1; l < r; l, r = l+1, r-1 {
		groups[l], groups[r] = groups[r], groups[l]
	}

	aligned := make(map[[2]int]scraper.EpisodeInfo, len(localUnique))
	for _, g := range groups {
		if g.j1-g.j0 == 1 {
			ps := provSeasons[g.j0]
			offset := 0
			for i := g.i0; i < g.i1; i++ {
				ls := localSeasons[i]
				for ep := 1; ep <= localMax[ls]; ep++ {
					if info, ok := direct[[2]int{ps, offset + ep}]; ok {
						aligned[[2]int{ls, ep}] = info
					}
				}
				offset += localSpan[i]
			}
		} else {
			ls := localSeasons[g.i0]
			var flat []scraper.EpisodeInfo
			for j := g.j0; j < g.j1; j++ {
				flat = append(flat, provEps[provSeasons[j]]...)
			}
			for ep := 1; ep <= localMax[ls] && ep <= len(flat); ep++ {
				aligned[[2]int{ls, ep}] = flat[ep-1]
			}
		}
	}

	hits := 0
	for k := range localUnique {
		if _, ok := aligned[k]; ok {
			hits++
		}
	}
	return aligned, hits, true
}

func sortedKeys[V any](m map[int]V) []int {
	ks := make([]int, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Ints(ks)
	return ks
}
