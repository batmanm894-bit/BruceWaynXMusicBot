package platforms

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Laky-64/gologging"
	"github.com/amarnathcjd/gogram/telegram"
	"resty.dev/v3"

	"main/internal/config"
	state "main/internal/core/models"
)

// RiteshAPI (api.riteshyt.in) is a download-only YouTube source, much like
// ShrutiAPI: GET /download?query=<videoId>&dl_type=audio&api_key=<key>
// answers with the raw MP3 bytes. Free keys last 30 days, so a dead
// (401/403) key is switched off until restart and the owner is alerted to
// generate a new one; a 429 only pauses that key for 10 minutes.

const PlatformRiteshAPI state.PlatformName = "RiteshAPI"

// Conversion on the API side can take a bit longer than the shared 20s
// client allows, so this platform uses its own client.
var riteshClient = resty.New().SetTimeout(60 * time.Second)

var riteshDeadKeys sync.Map

const riteshPermanentDeadline = math.MaxInt64

func riteshKeyCoolingDown(key string) bool {
	v, ok := riteshDeadKeys.Load(key)
	if !ok {
		return false
	}
	until, _ := v.(int64)
	return time.Now().Unix() < until
}

func riteshLiveKeyCount() int {
	n := 0
	for _, k := range config.RiteshAPIKeys {
		if !riteshKeyCoolingDown(k) {
			n++
		}
	}
	return n
}

func markRiteshKeyDead(key string, permanent bool, reason string) {
	wasAlreadyDead := riteshKeyCoolingDown(key)

	until := int64(riteshPermanentDeadline)
	if !permanent {
		until = time.Now().Add(10 * time.Minute).Unix()
	}
	riteshDeadKeys.Store(key, until)

	if wasAlreadyDead {
		return
	}
	if permanent {
		sendAdminAlert(fmt.Sprintf(
			"⚠️ RiteshAPI: key ending in %s is dead (%s). Generate a new "+
				"one (/generate in the RiteshAPI bot), put it in "+
				"RITESH_API_KEY and restart. %d other key(s) still active.",
			maskKey(key), reason, riteshLiveKeyCount(),
		))
		return
	}
	sendAdminAlert(fmt.Sprintf(
		"⚠️ RiteshAPI: key ending in %s is switched off for 10 minutes "+
			"(%s). %d other key(s) still active.",
		maskKey(key), reason, riteshLiveKeyCount(),
	))
}

// RiteshAPICoolingDown reports whether no RiteshAPI key can be used right
// now (none configured, or every key switched off).
func RiteshAPICoolingDown() bool {
	if len(config.RiteshAPIKeys) == 0 {
		return true
	}
	return riteshLiveKeyCount() == 0
}

type RiteshAPIPlatform struct {
	name state.PlatformName
}

func init() {
	Register(77, &RiteshAPIPlatform{
		name: PlatformRiteshAPI,
	})
}

func (r *RiteshAPIPlatform) Name() state.PlatformName {
	return r.name
}

func (r *RiteshAPIPlatform) CanGetTracks(query string) bool {
	return false
}

func (r *RiteshAPIPlatform) GetTracks(
	_ string,
	_ bool,
) ([]*state.Track, error) {
	return nil, errors.New("riteshapi is a download-only platform")
}

func (r *RiteshAPIPlatform) CanDownload(source state.PlatformName) bool {
	if config.RiteshAPIURL == "" || len(config.RiteshAPIKeys) == 0 {
		return false
	}
	return source == PlatformYouTube
}

func (r *RiteshAPIPlatform) Download(
	ctx context.Context,
	track *state.Track,
	_ *telegram.NewMessage,
) (string, error) {
	// Audio only: for /vplay this platform is deferred behind real video
	// sources (see platformSupportsVideo) and only gives audio as a last
	// resort.
	track.Video = false

	if f := findFile(track); f != "" {
		gologging.Debug("RiteshAPI: Download -> Cached File -> " + f)
		return f, nil
	}

	path := getPath(track, ".mp3")

	markDownloading(downloadKey(track))
	defer unmarkDownloading(downloadKey(track))

	if err := r.fetchAndSave(ctx, track.ID, path); err != nil {
		return "", err
	}

	if !fileExists(path) {
		return "", errors.New("empty file returned by API")
	}

	return path, nil
}

func (r *RiteshAPIPlatform) fetchAndSave(
	ctx context.Context,
	videoID, path string,
) error {
	if RiteshAPICoolingDown() {
		return errors.New("riteshapi cooling down: no usable key")
	}

	var lastErr error

	for _, key := range shuffledKeys(config.RiteshAPIKeys) {
		if riteshKeyCoolingDown(key) {
			continue
		}

		apiReqURL := fmt.Sprintf(
			"%s/download?query=%s&dl_type=audio&api_key=%s",
			strings.TrimRight(config.RiteshAPIURL, "/"),
			url.QueryEscape(videoID),
			url.QueryEscape(key),
		)

		resp, err := riteshClient.R().SetContext(ctx).Get(apiReqURL)
		// 502/503/504 are usually momentary: retry once after a short pause.
		if err == nil && resp.StatusCode() >= 502 && resp.StatusCode() <= 504 {
			select {
			case <-time.After(2 * time.Second):
			case <-ctx.Done():
				return ctx.Err()
			}
			resp, err = riteshClient.R().SetContext(ctx).Get(apiReqURL)
		}
		if err != nil {
			if errors.Is(err, context.Canceled) ||
				errors.Is(err, context.DeadlineExceeded) {
				return sanitizeAPIError(err, key)
			}
			lastErr = sanitizeAPIError(
				fmt.Errorf("riteshapi request failed: %w", err), key,
			)
			continue
		}

		if resp.StatusCode() >= 400 {
			msg := resp.String()
			if len(msg) > 200 {
				msg = msg[:200]
			}
			lastErr = sanitizeAPIError(fmt.Errorf(
				"riteshapi failed with status: %d body: %s",
				resp.StatusCode(), msg,
			), key)
			gologging.Debug("RiteshAPI: " + lastErr.Error())

			switch {
			case resp.StatusCode() == 401,
				resp.StatusCode() == 403 && isDeadKeyBody(msg):
				markRiteshKeyDead(key, true, "invalid key / plan expired")
			case resp.StatusCode() == 429:
				markRiteshKeyDead(key, false, "rate limit / quota exhausted")
			}
			continue
		}

		body := resp.Bytes()
		if len(body) == 0 {
			lastErr = errors.New("riteshapi returned an empty response")
			continue
		}
		// A JSON/HTML answer is an error message, not audio.
		if t := strings.TrimSpace(string(body[:min(len(body), 16)])); strings.HasPrefix(t, "{") ||
			strings.HasPrefix(t, "<") {
			lastErr = sanitizeAPIError(fmt.Errorf(
				"riteshapi returned a non-audio response: %s",
				strings.TrimSpace(string(body[:min(len(body), 200)])),
			), key)
			continue
		}

		if err := os.WriteFile(path, body, 0o600); err != nil {
			return fmt.Errorf("failed to write file: %w", err)
		}

		if err := verifyMediaFile(ctx, path); err != nil {
			os.Remove(path)
			lastErr = fmt.Errorf(
				"riteshapi returned a corrupt/truncated file: %w", err,
			)
			continue
		}

		return nil
	}

	if lastErr == nil {
		lastErr = errors.New("riteshapi: no usable keys")
	}
	return lastErr
}
