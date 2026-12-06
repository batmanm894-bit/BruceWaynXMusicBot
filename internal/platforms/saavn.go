/*
 * ● YukkiMusic
 * ○ A high-performance engine for streaming music in Telegram voicechats.
 *
 * Copyright (C) 2026 TheTeamVivek
 *
 * This program is free software: you can redistribute it and/or modify it under the
 * terms of the GNU General Public License as published by the Free Software Foundation,
 * either version 3 of the License, or (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful, but WITHOUT ANY
 * WARRANTY; without even the implied warranty of MERCHANTABILITY or FITNESS FOR A
 * PARTICULAR PURPOSE. See the GNU General Public License for more details.
 *
 * Repository: https://github.com/TheTeamVivek/YukkiMusic
 */

package platforms

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/url"
	"os"
	"regexp"
	"strings"
	"unicode"

	"github.com/Laky-64/gologging"
	"github.com/amarnathcjd/gogram/telegram"

	"main/internal/config"
	state "main/internal/core/models"
)

const PlatformSaavn state.PlatformName = "Saavn"

// Expected, non-fatal outcomes (the song simply is not on JioSaavn, or no
// clean Spotify title exists). They are not real failures, so the race
// logger shows them at debug level instead of as errors.
var (
	errSaavnNoMatch   = errors.New("saavn: no confident match")
	errSaavnNoSpotify = errors.New("saavn: no Spotify-resolved title available")
)

// saavnSearchResponse covers the JSON shape returned by the
// sumitkolhe/jiosaavn-api (a.k.a. saavn.dev) "/api/search/songs" endpoint.
// Only the fields this platform actually needs are declared.
type saavnResult struct {
	ID             string      `json:"id"`
	Name           string      `json:"name"`
	Duration       json.Number `json:"duration"`
	PrimaryArtists string      `json:"primaryArtists"`
	Artists        struct {
		Primary []struct {
			Name string `json:"name"`
		} `json:"primary"`
	} `json:"artists"`
	DownloadURL []struct {
		Quality string `json:"quality"`
		URL     string `json:"url"`
	} `json:"downloadUrl"`
}

type saavnSearchResponse struct {
	Success bool `json:"success"`
	Data    struct {
		Results []saavnResult `json:"results"`
	} `json:"data"`
}

// bestDownloadURL picks the highest-quality direct link from the
// downloadUrl array. The API lists qualities from lowest to highest
// (e.g. 12kbps ... 320kbps), so the last entry is normally the best - but
// this scans explicitly for "320kbps" first in case ordering ever changes.
func (r *saavnResult) bestDownloadURL() string {
	links := r.DownloadURL
	if len(links) == 0 {
		return ""
	}
	for _, l := range links {
		if l.Quality == "320kbps" {
			return l.URL
		}
	}
	return links[len(links)-1].URL
}

// saavnNoiseWords are common YouTube-title decorations that say nothing
// about which song it is, so they're ignored when comparing titles.
var saavnNoiseWords = map[string]bool{
	"official": true, "video": true, "audio": true, "lyrics": true,
	"lyrical": true, "lyric": true, "full": true, "song": true, "hd": true,
	"4k": true, "music": true, "visualizer": true, "ft": true, "feat": true,
	"the": true, "a": true, "and": true, "with": true,
}

// saavnTokens lowercases s, drops any (bracketed) / [bracketed] text and
// splits what's left into alphanumeric words, skipping noise words.
func saavnTokens(s string) []string {
	s = strings.ToLower(html.UnescapeString(s))

	var b strings.Builder
	depth := 0
	for _, r := range s {
		switch r {
		case '(', '[':
			depth++
			b.WriteRune(' ')
			continue
		case ')', ']':
			if depth > 0 {
				depth--
			}
			b.WriteRune(' ')
			continue
		}
		if depth > 0 {
			continue
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		} else {
			b.WriteRune(' ')
		}
	}

	var out []string
	for _, w := range strings.Fields(b.String()) {
		if !saavnNoiseWords[w] {
			out = append(out, w)
		}
	}
	return out
}

// saavnMatches reports whether a JioSaavn search hit is really the same
// song as the requested YouTube track. JioSaavn is searched by title text
// only, so without this check the top hit is often a different song, a
// cover or another version - and because it's fast it wins the download
// race and the wrong song ends up playing (and cached under the YouTube
// ID, so it keeps coming back).
func saavnMatches(track *state.Track, res *saavnResult) bool {
	if d, err := res.Duration.Int64(); err == nil && d > 0 && track.Duration > 0 {
		diff := int(d) - track.Duration
		if diff < 0 {
			diff = -diff
		}
		if diff > 10 {
			return false
		}
	}

	nameTokens := saavnTokens(res.Name)
	if len(nameTokens) == 0 {
		return false
	}

	titleSet := make(map[string]bool)
	for _, w := range saavnTokens(track.Title) {
		titleSet[w] = true
	}
	for _, w := range nameTokens {
		if !titleSet[w] {
			return false
		}
	}
	return true
}

// saavnMatchesQuery checks a JioSaavn hit against what the USER typed after
// /play (not against the YouTube video, which is often a different song or
// version). It accepts the hit when the song title and the typed words agree
// and most typed words are found in the title + artist names, so
// "tum hi ho" gives "Tum Hi Ho" but not just "Tum".
func saavnMatchesQuery(query string, res *saavnResult) bool {
	q := saavnTokens(query)
	name := saavnTokens(res.Name)
	if len(q) == 0 || len(name) == 0 {
		return false
	}
	qSet := map[string]bool{}
	for _, w := range q {
		qSet[w] = true
	}
	nameSet := map[string]bool{}
	for _, w := range name {
		nameSet[w] = true
	}

	nameInQuery := true
	for w := range nameSet {
		if !qSet[w] {
			nameInQuery = false
			break
		}
	}
	queryInName := true
	for w := range qSet {
		if !nameSet[w] {
			queryInName = false
			break
		}
	}
	if !nameInQuery && !queryInName {
		return false
	}

	cand := map[string]bool{}
	for w := range nameSet {
		cand[w] = true
	}
	for _, w := range saavnTokens(res.PrimaryArtists) {
		cand[w] = true
	}
	for _, a := range res.Artists.Primary {
		for _, w := range saavnTokens(a.Name) {
			cand[w] = true
		}
	}
	found := 0
	for w := range qSet {
		if cand[w] {
			found++
		}
	}
	return float64(found)/float64(len(qSet)) >= 0.6
}

// Patterns used by saavnCleanTitle to strip YouTube decorations.
var (
	saavnExtRe     = regexp.MustCompile(`(?i)\.(mov|mp4|mp3|mkv|wav|m4a)\s*$`)
	saavnBracketRe = regexp.MustCompile(`[\(\[\{][^\)\]\}]*[\)\]\}]`)
	saavnHashtagRe = regexp.MustCompile(`#\S+`)
	saavnYearRe    = regexp.MustCompile(`\b(19|20)\d{2}\b`)
	saavnJunkRe    = regexp.MustCompile(
		`(?i)\b(official|video|audio|lyrical|lyrics|lyric|full|songs?|hd|4k|new|latest|music|visualizer)\b`,
	)
)

// saavnCleanTitle turns a decorated YouTube title into a short search key
// JioSaavn can actually find, e.g.
//
//	"Tareefan - Harnoor (Official Video) | Jaymeet | New Punjabi Song 2022 | ..."
//	  -> "Tareefan - Harnoor"
//	"KHAAB | AKHIL | PARMISH VERMA | PUNJABI SONG 2025 | CROWN RECORDS"
//	  -> "KHAAB AKHIL"
//
// Long pipe-separated titles return zero hits from JioSaavn, so the search
// is built from the first meaningful segment (plus the second one when the
// first is a single word). It only changes the SEARCH text: hits are still
// validated against the real track by saavnMatches.
func saavnCleanTitle(title string) string {
	t := html.UnescapeString(title)
	t = saavnExtRe.ReplaceAllString(t, "")
	t = saavnBracketRe.ReplaceAllString(t, " ")
	t = saavnHashtagRe.ReplaceAllString(t, " ")

	var parts []string
	for _, seg := range strings.Split(t, "|") {
		seg = saavnJunkRe.ReplaceAllString(seg, " ")
		seg = saavnYearRe.ReplaceAllString(seg, " ")
		seg = strings.Join(strings.Fields(seg), " ")
		seg = strings.Trim(seg, "-–—:,. ")
		if seg != "" {
			parts = append(parts, seg)
		}
	}
	if len(parts) == 0 {
		return ""
	}

	out := parts[0]
	if len(strings.Fields(out)) < 2 && len(parts) > 1 {
		out += " " + parts[1]
	}
	return out
}

// saavnSearchVariants returns shorter search keys derived from a long,
// decorated YouTube title. JioSaavn returns "no results" for long titles
// like "Oh Sahib - Original Soundtrack Of ... | Artist", but finds the song
// fine from just "Oh Sahib". Every variant is validated against the real
// track afterwards, so trying more of them cannot play a wrong song by
// itself.
func saavnSearchVariants(title string) []string {
	cleaned := saavnCleanTitle(title)
	if cleaned == "" {
		return nil
	}

	var out []string
	seen := map[string]bool{strings.ToLower(strings.TrimSpace(title)): true}
	add := func(v string) {
		v = strings.Join(strings.Fields(v), " ")
		k := strings.ToLower(v)
		if len(v) < 2 || seen[k] {
			return
		}
		seen[k] = true
		out = append(out, v)
	}

	add(cleaned)

	// The part before " - ", " – " or ":" is usually the song name.
	if i := strings.IndexAny(cleaned, "-–—:"); i > 0 {
		add(cleaned[:i])
	}

	// Last resort: just the first few words.
	if w := strings.Fields(cleaned); len(w) > 4 {
		add(strings.Join(w[:4], " "))
	}

	return out
}

// saavnRelaxedPick is the fallback used when no hit passes the strict
// saavnMatches check (which needs EVERY word of the Saavn song name to
// appear in the YouTube title and the duration to be within 10s). It
// accepts the best hit whose name words are mostly found in the YouTube
// title / typed query and whose duration is within 20s. When the duration
// is unknown, every word of the name must match. Returns "" if nothing
// qualifies.
func saavnRelaxedPick(
	track *state.Track,
	searchText string,
	results []saavnResult,
) string {
	hay := map[string]bool{}
	for _, src := range []string{track.Title, searchText, track.Query} {
		for _, w := range saavnTokens(src) {
			hay[w] = true
		}
	}

	bestURL := ""
	bestScore := -1.0
	for i := range results {
		res := &results[i]

		name := saavnTokens(res.Name)
		if len(name) == 0 {
			continue
		}

		durDiff := 0
		haveDur := false
		if d, err := res.Duration.Int64(); err == nil && d > 0 &&
			track.Duration > 0 {
			haveDur = true
			durDiff = int(d) - track.Duration
			if durDiff < 0 {
				durDiff = -durDiff
			}
			if durDiff > 20 {
				continue
			}
		}

		found := 0
		for _, w := range name {
			if hay[w] {
				found++
			}
		}
		ratio := float64(found) / float64(len(name))

		need := 1.0
		if haveDur {
			need = 0.6
		}
		if ratio < need {
			continue
		}

		u := res.bestDownloadURL()
		if u == "" {
			continue
		}

		score := ratio*100 - float64(durDiff)
		if score > bestScore {
			bestScore = score
			bestURL = u
		}
	}

	return bestURL
}

type SaavnPlatform struct {
	name state.PlatformName
}

func init() {
	// JioSaavn doesn't know about YouTube video IDs - it has its own
	// catalog, so tracks are matched by title. Tried between ShrutiAPI (75)
	// and YT-DLP (60): it's a title-search match rather than an exact
	// video, but a self-hosted instance is generally quota-free, so it's
	// worth trying before falling back to yt-dlp's cookie/PO-token issues.
	Register(65, &SaavnPlatform{
		name: PlatformSaavn,
	})
}

func (s *SaavnPlatform) Name() state.PlatformName {
	return s.name
}

func (s *SaavnPlatform) CanGetTracks(query string) bool {
	return false
}

func (s *SaavnPlatform) GetTracks(
	_ string,
	_ bool,
) ([]*state.Track, error) {
	return nil, errors.New("saavn is a download-only platform")
}

func (s *SaavnPlatform) CanDownload(source state.PlatformName) bool {
	if len(config.SaavnAPIURLs) == 0 {
		return false
	}
	return source == PlatformYouTube
}

func (s *SaavnPlatform) Download(
	ctx context.Context,
	track *state.Track,
	statusMsg *telegram.NewMessage,
) (string, error) {
	// JioSaavn only serves audio - never claim tracks requested as video.
	if track.Video {
		return "", errors.New("saavn does not support video")
	}

	if f := findFile(track); f != "" {
		gologging.Debug("Saavn: Download -> Cached File -> " + f)
		return f, nil
	}
	return s.downloadToDisk(ctx, track)
}

func (s *SaavnPlatform) downloadToDisk(
	ctx context.Context,
	track *state.Track,
) (string, error) {
	path := getPath(track, ".mp3")

	markDownloading(downloadKey(track))
	defer unmarkDownloading(downloadKey(track))

	mediaURL, err := s.resolveDownloadURL(ctx, track)
	if err != nil {
		return "", err
	}

	if err := s.fetchAndSave(ctx, mediaURL, path); err != nil {
		return "", err
	}

	if !fileExists(path) {
		return "", errors.New("empty file returned by API")
	}

	if err := verifyMediaFile(ctx, path); err != nil {
		os.Remove(path)
		return "", err
	}

	return path, nil
}

// resolveDownloadURL searches JioSaavn's catalog by the track's title and
// returns the best-quality direct media URL for the first hit that really
// matches the requested track (see saavnMatches). Tries every configured
// base URL in order (self-hosted instances are interchangeable mirrors, not
// separate accounts, so there's no key rotation here like
// ShrutiAPI/FallenApi).
func (s *SaavnPlatform) resolveDownloadURL(
	ctx context.Context,
	track *state.Track,
) (string, error) {
	// The raw YouTube title (often full of decorations like "Slowed +
	// Reverb", "Official Video", channel names, etc.) is a weak search
	// key and is a common reason JioSaavn comes back with "no confident
	// match". Rather than trying the raw title first and only falling
	// back to Spotify's clean "Song - Artist" title after it fails (which
	// adds the Spotify lookup's own latency on top), both searches run at
	// the same time - whichever finds a confident match first is used,
	// and the other is abandoned.
	if track.Source == PlatformSpotify {
		// Already has a clean "Song - Artist" title - a second Spotify
		// lookup of the same title would be redundant.
		return s.searchAllBases(ctx, track, track.Title, false)
	}

	// The user's typed text is the truth. Try it first and accept the
	// JioSaavn song that matches what they typed (not the YouTube video).
	if q := strings.TrimSpace(track.Query); q != "" &&
		q != track.Title && !strings.HasPrefix(strings.ToLower(q), "http") {
		if u, err := s.searchAllBases(ctx, track, q, true); err == nil {
			gologging.DebugF("[Saavn] matched user's query %q", q)
			return u, nil
		} else {
			gologging.DebugF("[Saavn] query %q not matched: %v", q, err)
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	type result struct {
		url string
		err error
	}

	// queryCh carries the raw text the user actually typed after /play
	// (e.g. "jheel by hardik"). When present it's normally a far cleaner
	// search key than the YouTube video's own title, which is often
	// stuffed with channel names, hashtags and decorations that make
	// JioSaavn's search come back with no confident match - so it's tried
	// first, alongside (not instead of) the other two.
	queryCh := make(chan result, 1)
	// rawCh receives both the raw-title search and the cleaned-title
	// search below (two senders), so it needs room for two results.
	rawCh := make(chan result, 8)
	spotifyCh := make(chan result, 1)

	pending := 0

	if track.Query != "" && track.Query != track.Title {
		pending++
		go func() {
			gologging.DebugF(
				"[Saavn] Also trying user's raw query: %q",
				track.Query,
			)
			u, err := s.searchAllBases(ctx, track, track.Query, false)
			queryCh <- result{u, err}
		}()
	}

	pending++
	go func() {
		u, err := s.searchAllBases(ctx, track, track.Title, false)
		rawCh <- result{u, err}
	}()

	// Long decorated YouTube titles often return "no results" from
	// JioSaavn, so also search with shorter versions of the title
	// (cleaned, song-name-only, first words).
	for _, variant := range saavnSearchVariants(track.Title) {
		variant := variant
		pending++
		go func() {
			gologging.DebugF(
				"[Saavn] Also trying title variant: %q -> %q",
				track.Title,
				variant,
			)
			u, err := s.searchAllBases(ctx, track, variant, false)
			rawCh <- result{u, err}
		}()
	}

	pending++
	go func() {
		betterTitle := SearchTitle(track.Title)
		if betterTitle == "" || betterTitle == track.Title {
			spotifyCh <- result{"", errSaavnNoSpotify}
			return
		}
		gologging.DebugF(
			"[Saavn] Also trying Spotify-resolved title: %q -> %q",
			track.Title,
			betterTitle,
		)
		retryTrack := *track
		retryTrack.Title = betterTitle
		u, err := s.searchAllBases(ctx, &retryTrack, betterTitle, false)
		spotifyCh <- result{u, err}
	}()

	// select (not a fixed read order) so whichever candidate actually
	// finishes first with a confident match wins immediately - the rest
	// are canceled and their results, if they ever arrive, are ignored.
	var firstErr, spotifyErr error
	for i := 0; i < pending; i++ {
		select {
		case r := <-queryCh:
			if r.err == nil {
				cancel()
				return r.url, nil
			}
			if firstErr == nil {
				firstErr = r.err
			}
		case r := <-rawCh:
			if r.err == nil {
				cancel()
				return r.url, nil
			}
			if firstErr == nil {
				firstErr = r.err
			}
		case r := <-spotifyCh:
			if r.err == nil {
				cancel()
				return r.url, nil
			}
			// "No Spotify title" says nothing about why Saavn failed, so
			// keep it only as a last resort and let the real error win.
			if errors.Is(r.err, errSaavnNoSpotify) {
				spotifyErr = r.err
			} else if firstErr == nil {
				firstErr = r.err
			}
		}
	}

	if firstErr == nil {
		firstErr = spotifyErr
	}
	return "", firstErr
}

// searchAllBases tries every configured JioSaavn base URL in order,
// searching by title and validating each hit against origTrack (duration +
// title tokens, see saavnMatches). origTrack is kept separate from title so
// a retry can search using a Spotify-resolved title while still validating
// against the real track's duration/ID.
func (s *SaavnPlatform) searchAllBases(
	ctx context.Context,
	origTrack *state.Track,
	title string,
	byQuery bool,
) (string, error) {
	var lastErr error

	for _, base := range config.SaavnAPIURLs {
		searchURL := fmt.Sprintf(
			"%s/api/search/songs?query=%s&limit=5",
			base,
			url.QueryEscape(title),
		)

		resp, err := rc.R().SetContext(ctx).Get(searchURL)
		if err != nil {
			lastErr = fmt.Errorf("saavn search at %s failed: %w", base, err)
			continue
		}

		if resp.StatusCode() >= 400 {
			lastErr = fmt.Errorf(
				"saavn search at %s failed with status: %d body: %s",
				base, resp.StatusCode(), resp.String(),
			)
			gologging.Debug("Saavn: search failed, trying next -> " + lastErr.Error())
			continue
		}

		var parsed saavnSearchResponse
		if err := json.Unmarshal(resp.Bytes(), &parsed); err != nil {
			lastErr = fmt.Errorf("saavn: failed to parse response from %s: %w", base, err)
			continue
		}

		if !parsed.Success || len(parsed.Data.Results) == 0 {
			lastErr = fmt.Errorf("saavn: no results for %q on %s", title, base)
			gologging.Debug("Saavn: " + lastErr.Error())
			continue
		}

		var mediaURL string
		for i := range parsed.Data.Results {
			res := &parsed.Data.Results[i]
			ok := false
			if byQuery {
				ok = saavnMatchesQuery(title, res)
			} else {
				ok = saavnMatches(origTrack, res)
			}
			if !ok {
				continue
			}
			mediaURL = res.bestDownloadURL()
			if mediaURL != "" {
				break
			}
		}

		if mediaURL == "" && !byQuery {
			if u := saavnRelaxedPick(origTrack, title, parsed.Data.Results); u != "" {
				gologging.Debug("Saavn: relaxed match used for " + title)
				mediaURL = u
			}
		}

		if mediaURL == "" {
			lastErr = fmt.Errorf("%w for %q on %s", errSaavnNoMatch, title, base)
			gologging.Debug("Saavn: " + lastErr.Error())
			continue
		}

		return mediaURL, nil
	}

	if lastErr == nil {
		lastErr = errors.New("saavn: no endpoints configured")
	}
	return "", lastErr
}

// fetchAndSave downloads the resolved media URL straight to disk.
func (s *SaavnPlatform) fetchAndSave(
	ctx context.Context,
	mediaURL, path string,
) error {
	resp, err := rc.R().SetContext(ctx).Get(mediaURL)
	if err != nil {
		return fmt.Errorf("saavn: failed to download media: %w", err)
	}

	if resp.StatusCode() >= 400 {
		return fmt.Errorf(
			"saavn: media download failed with status: %d", resp.StatusCode(),
		)
	}

	body := resp.Bytes()
	if len(body) == 0 {
		return errors.New("saavn: media download returned an empty response")
	}

	if err := os.WriteFile(path, body, 0o600); err != nil {
		return fmt.Errorf("failed to write file: %w", err)
	}

	return nil
}
