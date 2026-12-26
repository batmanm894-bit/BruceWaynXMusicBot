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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Laky-64/gologging"
	"github.com/amarnathcjd/gogram/telegram"
	"resty.dev/v3"

	state "main/internal/core/models"
	"main/internal/config"
	"main/internal/cookies"
	"main/internal/database"
	"main/internal/utils"
)

// TODO: NOT TESTED YET

type platformEntry struct {
	platform state.Platform
	priority int
}

type PlatformRegistry struct {
	platforms []platformEntry
	mu        sync.RWMutex
}

var (
	registry = &PlatformRegistry{
		platforms: make([]platformEntry, 0),
	}
	rc = resty.New().SetTimeout(20 * time.Second)
)

// Register adds a platform to the registry with given priority
func Register(priority int, p state.Platform) {
	registry.mu.Lock()
	defer registry.mu.Unlock()

	registry.platforms = append(registry.platforms, platformEntry{p, priority})
	sort.Slice(registry.platforms, func(i, j int) bool {
		return registry.platforms[i].priority > registry.platforms[j].priority
	})
}

// GetOrderedPlatforms returns all platforms sorted by priority
func GetOrderedPlatforms() []state.Platform {
	registry.mu.RLock()
	defer registry.mu.RUnlock()

	res := make([]state.Platform, len(registry.platforms))
	for i, e := range registry.platforms {
		res[i] = e.platform
	}
	return res
}

func findPlatform(url string) state.Platform {
	for _, p := range GetOrderedPlatforms() {
		if IsDisabled(p.Name()) {
			continue
		}
		if p.CanGetTracks(url) {
			return p
		}
	}
	return nil
}

// GetTracks extracts tracks from the given query or message context
func GetTracks(m *telegram.NewMessage, video bool) ([]*state.Track, error) {
	gologging.Debug("GetTracks called | video: " + strconv.FormatBool(video))

	// 1. URL Processing
	//
	// Links typed in the command message itself always win. Links inside
	// the message being replied to are only used for a bare "/play" (no
	// text after the command) - otherwise "/play some song" sent as a
	// reply to any message containing a link (including the bot's own
	// "now playing" message) would play that link instead of the song
	// the user actually asked for.
	urls := utils.ExtractOwnURLs(m)
	if len(urls) == 0 && m.Args() == "" {
		urls, _ = utils.ExtractURLs(m)
	}
	if len(urls) > 0 {
		gologging.Debug("URLs detected in message: " + strconv.Itoa(len(urls)))
		tracks, errs := processURLs(urls, video)
		if len(tracks) > 0 {
			gologging.Info("Returning tracks from URLs")
			return tracks, nil
		}

		if !hasPlayableReply(m) {
			return nil, combineErrors("no supported platform for given URL(s)", errs)
		}
		gologging.Debug("URL extraction failed, falling back to reply media check")
	}

	// 2. Query/Search Processing
	if query := m.Args(); query != "" {
		gologging.Info("Processing search query: " + query)
		tracks, err := processSearchQuery(query, video)
		if err == nil && len(tracks) > 0 {
			return tracks, nil
		}
	}

	// 3. Reply Chain Processing
	if m.IsReply() {
		return processReplyChain(m)
	}

	gologging.Info("No tracks found after checking URLs, Query, and Replies")
	return nil, errors.New("no tracks found")
}

func processURLs(urls []string, video bool) ([]*state.Track, []string) {
	var allTracks []*state.Track
	var errs []string

	for _, url := range urls {
		gologging.Info("Processing URL: " + url)
		p := findPlatform(url)
		if p == nil {
			errMsg := "No platform found for URL: " + url
			gologging.Error(errMsg)
			errs = append(errs, errMsg)
			continue
		}

		gologging.Debug("Matched platform [" + string(p.Name()) + "] for URL: " + url)
		tracks, err := p.GetTracks(url, video)
		if err != nil {
			if strings.Contains(err.Error(), "failed to extract metadata") {
				gologging.Debug("Silent skip: metadata extraction failed for " + url)
				continue
			}
			errMsg := string(p.Name()) + ": " + err.Error()
			gologging.Error(errMsg)
			errs = append(errs, errMsg)
			continue
		}

		gologging.Info("Tracks found: " + strconv.Itoa(len(tracks)))
		allTracks = append(allTracks, tracks...)
	}
	return allTracks, errs
}

func processSearchQuery(query string, video bool) ([]*state.Track, error) {
	if p := findPlatform(query); p != nil && p.Name() != PlatformYouTube {
		gologging.Debug("Query matches specific platform: " + string(p.Name()))
		tracks, err := p.GetTracks(query, video)
		if err == nil && len(tracks) > 0 {
			gologging.Info("Query handled by platform: " + string(p.Name()))
			return tracks, nil
		}
	}

	gologging.Info("Searching YouTube with query: " + query)
	tracks, err := yt.GetTracks(query, video)
	if err != nil {
		gologging.Error("YouTube search failed: " + err.Error())
		return nil, err
	}

	if len(tracks) > 0 {
		gologging.Info("YouTube search successful, returning top result")
		top := tracks[0]
		// Keep what the user actually typed - it's normally a cleaner
		// search key for other platforms (e.g. Saavn) than the YouTube
		// video's own title. See saavn.go.
		top.Query = query
		return []*state.Track{top}, nil
	}

	gologging.Debug("YouTube search returned 0 results for: " + query)
	return nil, nil
}

// SearchQuery returns multiple YouTube search results for the given plain
// text query (unlike the internal single-best-match search pipeline used
// for /play). Used by callers (like the autoplay feature) that need several
// candidate tracks to choose from without a *telegram.NewMessage context.
func SearchQuery(query string, video bool) ([]*state.Track, error) {
	return yt.GetTracks(query, video)
}

func processReplyChain(m *telegram.NewMessage) ([]*state.Track, error) {
	gologging.Debug("Message is a reply, resolving media chain...")
	target, isVideo, err := findMediaInReply(m)
	if err != nil {
		gologging.Info("Reply chain does not contain valid media")
		return nil, err
	}

	tg := &TelegramPlatform{}
	track, err := tg.GetTracksByMessage(target)
	if err != nil {
		gologging.Error("Failed to get track from Telegram reply: " + err.Error())
		return nil, err
	}

	track.Video = isVideo
	if isVideo {
		noThumb, err := database.ThumbnailsDisabled(m.ChannelID())
		if err != nil || !noThumb {

			gologging.Debug(
				"Reply media is video, handling thumbnail for ID: " + track.ID,
			)
			downloadThumbnail(target, track)
		}
	}

	gologging.Info("Returning track from Telegram reply")
	return []*state.Track{track}, nil
}

// Download attempts to download a track using available downloaders.
//
// For audio, when more than one platform can handle the source, it races
// them concurrently (see raceDownload) so playback starts via whichever
// platform responds first. For video, or when only one platform is
// eligible, it tries platforms one at a time in priority order.
func Download(
	ctx context.Context,
	track *state.Track,
	statusMsg *telegram.NewMessage,
) (string, error) {
	gologging.Debug(
		"Download requested for track: " + track.ID + " | Source: " + string(
			track.Source,
		),
	)

	var candidates []state.Platform
	var audioOnlyFallbacks []state.Platform
	switchedOff := 0
	for _, p := range GetOrderedPlatforms() {
		// Owner switched this platform off (/platform <name> off): never try it.
		if IsDisabled(p.Name()) {
			gologging.Debug("Platform [" + string(p.Name()) + "] is switched off by owner, skipping")
			switchedOff++
			continue
		}
		if !p.CanDownload(track.Source) {
			gologging.Debug(
				"Platform [" + string(p.Name()) + "] cannot download source: " + string(track.Source),
			)
			continue
		}

		// Some platforms (FallenApi, SoundCloud) never return real video -
		// they silently force track.Video = false and hand back audio
		// instead. If they're tried first (by priority) for a /vplay
		// request, they "succeed" immediately with audio-only, and a
		// platform that could have given real video (YtDlp, ShrutiAPI)
		// never gets a chance. So for video requests, push audio-only
		// platforms to the back: only used if nothing else can serve it.
		if track.Video && !platformSupportsVideo(p) {
			gologging.Debug(
				"Platform [" + string(p.Name()) + "] doesn't support video, deferring for video request",
			)
			audioOnlyFallbacks = append(audioOnlyFallbacks, p)
			continue
		}

		candidates = append(candidates, p)
	}

	if len(candidates) == 0 {
		candidates = audioOnlyFallbacks
	} else {
		candidates = append(candidates, audioOnlyFallbacks...)
	}

	if len(candidates) == 0 {
		msg := "no downloader available for source: " + string(track.Source)
		if switchedOff > 0 {
			msg += " (some platforms are switched off by owner)"
		}
		return "", errors.New(msg)
	}

	// Video needs a full local (muxed) file before it can play at all, so
	// there's no "instant" benefit to racing - try platforms one by one
	// like before, so only one ever writes to disk at a time.
	if track.Video || len(candidates) == 1 {
		return sequentialDownload(ctx, candidates, track, statusMsg)
	}

	return raceDownload(ctx, candidates, track, statusMsg)
}

// platformSupportsVideo reports whether p can actually deliver real video.
// FallenApi and SoundCloud both silently force track.Video = false and
// return audio instead, so they must never be picked ahead of a real
// video-capable platform (YtDlp, ShrutiAPI, Telegram) for a /vplay request.
func platformSupportsVideo(p state.Platform) bool {
	switch p.Name() {
	case PlatformFallenApi, PlatformSoundCloud, PlatformSaavn, PlatformRiteshAPI, PlatformTypeTube:
		return false
	default:
		return true
	}
}

// sequentialDownload tries candidates one at a time, in priority order,
// stopping at the first success.
func sequentialDownload(
	ctx context.Context,
	candidates []state.Platform,
	track *state.Track,
	statusMsg *telegram.NewMessage,
) (string, error) {
	var errs []string

	for _, p := range candidates {
		gologging.Debug("Attempting download with platform: " + string(p.Name()))
		path, err := p.Download(ctx, track, statusMsg)
		if err == nil {
			gologging.Info("Download successful via " + string(p.Name()) + " -> " + path)
			return path, nil
		}

		if errors.Is(err, context.Canceled) {
			gologging.Debug("Download canceled by context (user/system request)")
			return "", err
		}

		errMsg := string(p.Name()) + ": " + err.Error()
		gologging.Error("Download failed with " + errMsg)
		errs = append(errs, errMsg)
	}

	return "", combineErrors("Multiple download errors occurred", errs)
}

type raceResult struct {
	platform state.Platform
	path     string
	err      error
	tag      string
}

// raceStaggerDelay is how long each lower-priority race candidate waits
// (multiplied by its position in the candidate list) before it starts.
// The whole point of racing is speed, but running every candidate flat-out
// at once means N simultaneous HTTP calls (or, for yt-dlp, a whole extra
// OS process) per song - on a free-tier host (Render/Railway free plans)
// that adds up fast under any real load. Staggering means the first
// (highest-priority, normally fastest/most reliable) candidate starts
// immediately, and each one after it only actually starts running if the
// ones before it haven't already won - so most requests only ever need
// the one, fast candidate, and the heavier ones stay idle instead of
// burning CPU/RAM/quota for no reason.
const raceStaggerDelay = 2 * time.Second

// raceDownload runs every candidate platform's Download concurrently under
// a shared cancellable context. Whichever platform returns success first
// wins: its result is returned immediately and every other candidate is
// canceled right away via raceCtx, so it stops as soon as it next checks
// its context (typically before it does anything that touches disk).
//
// Each candidate is given its own shallow copy of the track, since
// platforms like FallenApi mutate track fields (e.g. forcing Video=false);
// without a copy per goroutine, concurrent platforms would race on the same
// struct. The track ID itself is left untouched, so whichever platform
// wins still caches (in the background) to the normal, canonical filename
// - no rename/relink step needed, and future replays cache-hit normally.
// raceDelayFor returns how long p should wait before starting, given its
// position i in the (priority-ordered) candidate list. ShrutiAPI, being
// the fastest/most reliable in practice, always goes first with no delay.
// FallenApi and Saavn are both lightweight HTTP-API lookups, so they're
// given the same delay and start together right after - there's no real
// resource benefit to staggering two cheap HTTP calls apart from each
// other. But that stagger only makes sense while ShrutiAPI is actually in
// the running: if it's currently cooling down after a 429, it fails
// instantly with no network call at all, so there's nothing to wait for -
// FallenApi/Saavn start immediately instead. YtDlp spawns a real OS
// process, so it still gets a small head start for the others to try
// first - but only one raceStaggerDelay's worth (same as FallenApi/Saavn),
// not two: with valid cookies it resolves a stream URL quickly and
// reliably, so handicapping it further than that just means it loses
// races it could otherwise win. Any other platform that ends up in a race
// falls back to plain index-based staggering.
func raceDelayFor(p state.Platform, i int) time.Duration {
	switch p.Name() {
	case PlatformShrutiAPI:
		return 0
	case PlatformFallenApi, PlatformSaavn, PlatformRiteshAPI, PlatformTypeTube:
		if ShrutiAPICoolingDown() || IsDisabled(PlatformShrutiAPI) {
			return 0
		}
		return raceStaggerDelay
	case PlatformYtDlp:
		// If the cheap HTTP-API sources are already known to be dead
		// (ShrutiAPI in its 429 cooldown and every FallenApi key marked
		// dead/rate-limited), yt-dlp is realistically the only source
		// left that can win - waiting behind them just adds latency.
		if (ShrutiAPICoolingDown() || IsDisabled(PlatformShrutiAPI)) &&
			(fallenAllKeysDown() || IsDisabled(PlatformFallenApi)) {
			return 0
		}
		return raceStaggerDelay / 2
	default:
		return time.Duration(i) * raceStaggerDelay
	}
}

func raceDownload(
	ctx context.Context,
	candidates []state.Platform,
	track *state.Track,
	statusMsg *telegram.NewMessage,
) (string, error) {
	gologging.Debug(
		"Racing platforms [" + joinPlatformNames(candidates) + "] for track " + track.ID,
	)

	raceCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	results := make(chan raceResult, len(candidates))
	for i, p := range candidates {
		i, p := i, p
		trackCopy := *track
		// Give every racer its own temp file name (see raceTagPrefix).
		tag := raceTagPrefix + strconv.Itoa(i)
		trackCopy.DownloadTag = tag

		// Every candidate past the first waits its turn (see
		// raceStaggerDelay) - only the highest-priority one starts
		// immediately. A staggered candidate still gets canceled and
		// skips its wait entirely the moment an earlier one wins.
		delay := raceDelayFor(p, i)

		go func() {
			if delay > 0 {
				select {
				case <-time.After(delay):
				case <-raceCtx.Done():
					results <- raceResult{platform: p, path: "", err: raceCtx.Err(), tag: tag}
					return
				}
			}
			path, err := p.Download(raceCtx, &trackCopy, statusMsg)
			results <- raceResult{platform: p, path: path, err: err, tag: tag}
		}()
	}

	var errs []string
	for i := 0; i < len(candidates); i++ {
		res := <-results

		if res.err == nil {
			cancel() // stop every other candidate immediately
			winPath := finalizeRaceWinner(res.tag, res.path)
			gologging.Info(
				"Race won by " + string(res.platform.Name()) + " -> " + winPath,
			)

			// Once every loser has actually stopped, delete whatever
			// partial files they left behind (never the winner's).
			remaining := len(candidates) - i - 1
			go func() {
				for j := 0; j < remaining; j++ {
					<-results
				}
				cleanupRaceFiles(track, winPath)
			}()
			return winPath, nil
		}

		if errors.Is(res.err, context.Canceled) {
			// Either this candidate lost the race, or the caller canceled
			// the whole download - not a real failure either way.
			continue
		}

		errMsg := string(res.platform.Name()) + ": " + res.err.Error()
		if errors.Is(res.err, errSaavnNoMatch) || errors.Is(res.err, errSaavnNoSpotify) {
			// Song just isn't on JioSaavn - normal, not an error.
			gologging.Debug("Race candidate skipped: " + errMsg)
		} else {
			gologging.Error("Race candidate failed: " + errMsg)
		}
		errs = append(errs, errMsg)
	}

	cleanupRaceFiles(track, "")

	if len(errs) > 0 {
		return "", combineErrors("Multiple download errors occurred", errs)
	}

	// Every candidate came back canceled - the caller's context was
	// canceled (not a race loss for all of them, since one always "wins"
	// unless the outer ctx itself died).
	return "", context.Canceled
}

func joinPlatformNames(platforms []state.Platform) string {
	names := make([]string, len(platforms))
	for i, p := range platforms {
		names[i] = string(p.Name())
	}
	return strings.Join(names, ", ")
}

var (
	prefetching   = make(map[string]bool)
	prefetchingMu sync.Mutex
)

// Prefetch warms up a track's download in the background, without
// blocking the caller and without a status message. Call it as soon as the
// current track starts playing, passing the next queued track, so its
// stream URL is resolved (and its background disk-cache started) well
// before it's actually needed - instead of only starting that work once
// the current track finishes.
//
// Safe to call with a track that's already cached (no-op) or already being
// prefetched (no-op, deduplicated by track ID).
func Prefetch(track *state.Track) {
	if track == nil {
		return
	}

	if f := findFile(track); f != "" {
		return
	}

	prefetchingMu.Lock()
	if prefetching[track.ID] {
		prefetchingMu.Unlock()
		return
	}
	prefetching[track.ID] = true
	prefetchingMu.Unlock()

	go func() {
		defer func() {
			prefetchingMu.Lock()
			delete(prefetching, track.ID)
			prefetchingMu.Unlock()
		}()

		// Best-effort only: with many chats active at once, don't let
		// background prefetching queue up for a yt-dlp slot that a real
		// play request might need. If the pool's already full, just skip -
		// the track will still download normally (without pre-warming)
		// once it's actually needed.
		if ytdlpBusy() {
			gologging.Debug("Prefetch skipped (yt-dlp pool at capacity): " + track.ID)
			return
		}

		gologging.Debug("Prefetching next track: " + track.ID)
		if _, err := Download(context.Background(), track, nil); err != nil &&
			!errors.Is(err, context.Canceled) {
			gologging.Debug("Prefetch failed for " + track.ID + ": " + err.Error())
		}
	}()
}

// --- Helpers ---

func findMediaInReply(m *telegram.NewMessage) (*telegram.NewMessage, bool, error) {
	curr, err := m.GetReplyMessage()
	if err != nil {
		gologging.Error("Failed to fetch initial reply: " + err.Error())

		// gogram's IsReply() returns true for messages that carry a reply
		// header without an actual replied-to message id - e.g. topic/forum
		// messages, or the top message of a linked-channel discussion
		// thread. GetReplyMessage() then calls channels.getMessages with an
		// empty id vector and Telegram returns MESSAGE_IDS_EMPTY. That's not
		// a real failure, it just means "this isn't really a reply" - so
		// treat it the same as "no media in reply" instead of surfacing the
		// raw API error to the user.
		if strings.Contains(err.Error(), "MESSAGE_IDS_EMPTY") {
			return nil, false, errors.New("⚠️ Reply with a valid media (audio/video)")
		}

		return nil, false, fmt.Errorf("failed to get replied message: %w", err)
	}

	for i := 0; i < 2; i++ {
		gologging.Debug(
			"Checking reply level " + strconv.Itoa(i+1) + " for playable media",
		)
		if v, a := playableMedia(curr); v || a {
			gologging.Debug(
				"Found media in reply chain | isVideo: " + strconv.FormatBool(v),
			)
			return curr, v, nil
		}

		if !curr.IsReply() {
			break
		}

		next, err := curr.GetReplyMessage()
		if err != nil {
			gologging.Debug("Reply chain ended due to error: " + err.Error())
			break
		}
		curr = next
	}

	return nil, false, errors.New("⚠️ Reply with a valid media (audio/video)")
}

func downloadThumbnail(m *telegram.NewMessage, t *state.Track) {
	if err := os.MkdirAll("cache", os.ModePerm); err != nil {
		gologging.Error("Thumbnail cache creation failed: " + err.Error())
		return
	}

	dest := filepath.Join("cache", "thumb_"+t.ID+".jpg")
	if _, err := os.Stat(dest); os.IsNotExist(err) {
		gologging.Debug("Downloading thumbnail to: " + dest)
		path, err := m.Download(&telegram.DownloadOptions{
			ThumbOnly: true,
			FileName:  dest,
		})
		if err == nil {
			t.Artwork = path
			gologging.Debug("Thumbnail successfully linked: " + path)
		} else {
			gologging.Error("Thumbnail download failed: " + err.Error())
		}
	} else {
		gologging.Debug("Using cached thumbnail for track: " + t.ID)
		t.Artwork = dest
	}
}

func hasPlayableReply(m *telegram.NewMessage) bool {
	if !m.IsReply() {
		return false
	}
	rmsg, err := m.GetReplyMessage()
	if err != nil {
		return false
	}
	v, a := playableMedia(rmsg)
	return v || a
}

func combineErrors(prefix string, errs []string) error {
	if len(errs) == 0 {
		return errors.New(prefix)
	}
	return errors.New(prefix + "\n• " + strings.Join(errs, "\n• "))
}

func Init() (func(), error) {
	// These need config to be loaded first (config.Load() runs in main(),
	// before this), so they can't be done at package-init time.
	cookies.Init()

	if config.ProxyURL != "" {
		rc.SetProxy(config.ProxyURL)
		gologging.Info("Outbound requests (YouTube, etc.) routed through configured proxy")
	}

	return func() {
		rc.Close()
	}, nil
}
