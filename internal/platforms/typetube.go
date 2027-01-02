package platforms

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Laky-64/gologging"
	"github.com/amarnathcjd/gogram/telegram"
	typetube "github.com/playeon/TypeTube-Go"

	"main/internal/config"
	state "main/internal/core/models"
)

// TypeTube is a download-only YouTube source (SDK: playeon/TypeTube-Go).
// Resolve(<youtube url>) gives a media handle and DownloadAudio writes the
// best audio (m4a) straight to disk. Several keys can be given in
// TYPETUBE_API_KEY (comma separated); a dead key (invalid/expired) is
// switched off until restart and the owner is alerted, a rate-limited key
// only pauses for 10 minutes.

const PlatformTypeTube state.PlatformName = "TypeTube"

// typeTubeTimeout bounds one whole resolve+download attempt per key.
const typeTubeTimeout = 90 * time.Second

var typeTubeDeadKeys sync.Map

const typeTubePermanentDeadline = math.MaxInt64

func typeTubeKeyCoolingDown(key string) bool {
	v, ok := typeTubeDeadKeys.Load(key)
	if !ok {
		return false
	}
	until, _ := v.(int64)
	return time.Now().Unix() < until
}

func typeTubeLiveKeyCount() int {
	n := 0
	for _, k := range config.TypeTubeAPIKeys {
		if !typeTubeKeyCoolingDown(k) {
			n++
		}
	}
	return n
}

func markTypeTubeKeyDead(key string, permanent bool, reason string) {
	wasAlreadyDead := typeTubeKeyCoolingDown(key)

	until := int64(typeTubePermanentDeadline)
	if !permanent {
		until = time.Now().Add(10 * time.Minute).Unix()
	}
	typeTubeDeadKeys.Store(key, until)

	if wasAlreadyDead {
		return
	}
	if permanent {
		sendAdminAlert(fmt.Sprintf(
			"⚠️ TypeTube: key ending in %s is dead (%s). Put a new one in "+
				"TYPETUBE_API_KEY and restart. %d other key(s) still active.",
			maskKey(key), reason, typeTubeLiveKeyCount(),
		))
		return
	}
	sendAdminAlert(fmt.Sprintf(
		"⚠️ TypeTube: key ending in %s is switched off for 10 minutes "+
			"(%s). %d other key(s) still active.",
		maskKey(key), reason, typeTubeLiveKeyCount(),
	))
}

// TypeTubeCoolingDown reports whether no TypeTube key can be used right now
// (none configured, or every key switched off).
func TypeTubeCoolingDown() bool {
	if len(config.TypeTubeAPIKeys) == 0 {
		return true
	}
	return typeTubeLiveKeyCount() == 0
}

func typeTubeRetryable(err error) bool {
	if err == nil {
		return false
	}
	m := err.Error()
	return strings.Contains(m, "UPSTREAM_REJECTED") ||
		strings.Contains(m, "ECONNREFUSED")
}

// classifyTypeTubeError decides what a failed attempt means for the key.
// The SDK's error type isn't relied on, only its message.
func classifyTypeTubeError(msg string) (permanent, temporary bool, reason string) {
	m := strings.ToLower(msg)
	switch {
	case strings.Contains(m, "429"),
		strings.Contains(m, "rate limit"),
		strings.Contains(m, "rate-limit"),
		strings.Contains(m, "quota"),
		strings.Contains(m, "too many requests"):
		return false, true, "rate limit / quota exhausted"
	case strings.Contains(m, "401"),
		strings.Contains(m, "unauthorized"),
		strings.Contains(m, "invalid api key"),
		strings.Contains(m, "invalid key"),
		strings.Contains(m, "plan expired"),
		strings.Contains(m, "key expired"),
		strings.Contains(m, "suspended"),
		strings.Contains(m, "revoked"):
		return true, false, "invalid key / plan expired"
	}
	return false, false, ""
}

type TypeTubePlatform struct {
	name state.PlatformName
}

func init() {
	Register(79, &TypeTubePlatform{
		name: PlatformTypeTube,
	})
}

func (t *TypeTubePlatform) Name() state.PlatformName {
	return t.name
}

func (t *TypeTubePlatform) CanGetTracks(query string) bool {
	return false
}

func (t *TypeTubePlatform) GetTracks(
	_ string,
	_ bool,
) ([]*state.Track, error) {
	return nil, errors.New("typetube is a download-only platform")
}

func (t *TypeTubePlatform) CanDownload(source state.PlatformName) bool {
	if len(config.TypeTubeAPIKeys) == 0 {
		return false
	}
	return source == PlatformYouTube
}

func (t *TypeTubePlatform) Download(
	ctx context.Context,
	track *state.Track,
	_ *telegram.NewMessage,
) (string, error) {
	// Audio only: for /vplay this platform is deferred behind real video
	// sources (see platformSupportsVideo).
	track.Video = false

	if f := findFile(track); f != "" {
		gologging.Debug("TypeTube: Download -> Cached File -> " + f)
		return f, nil
	}

	input := track.URL
	if input == "" {
		input = "https://www.youtube.com/watch?v=" + track.ID
	}

	path := getPath(track, ".m4a")

	markDownloading(downloadKey(track))
	defer unmarkDownloading(downloadKey(track))

	if err := t.fetchAndSave(ctx, input, path); err != nil {
		return "", err
	}

	if !fileExists(path) {
		return "", errors.New("empty file returned by TypeTube")
	}

	return path, nil
}

func (t *TypeTubePlatform) fetchAndSave(
	ctx context.Context,
	input, path string,
) error {
	if TypeTubeCoolingDown() {
		return errors.New("typetube cooling down: no usable key")
	}

	var lastErr error

	for _, key := range shuffledKeys(config.TypeTubeAPIKeys) {
		if typeTubeKeyCoolingDown(key) {
			continue
		}

		err := typeTubeDownloadWithKey(ctx, key, input, path)
		// Temporary upstream/connection failures: retry twice, backing off
		// (about 2s, then 4s, plus jitter).
		for attempt := 0; attempt < 2 && typeTubeRetryable(err); attempt++ {
			wait := time.Duration(2<<attempt)*time.Second +
				time.Duration(time.Now().UnixNano()%int64(time.Second))
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return ctx.Err()
			}
			os.Remove(path)
			err = typeTubeDownloadWithKey(ctx, key, input, path)
		}
		if err == nil {
			if verr := verifyMediaFile(ctx, path); verr != nil {
				os.Remove(path)
				lastErr = fmt.Errorf(
					"typetube returned a corrupt/truncated file: %w", verr,
				)
				continue
			}
			return nil
		}

		if ctx.Err() != nil {
			return ctx.Err()
		}

		os.Remove(path)
		lastErr = sanitizeAPIError(
			fmt.Errorf("typetube failed: %w", err), key,
		)
		gologging.Debug("TypeTube: " + lastErr.Error())

		permanent, temporary, reason := classifyTypeTubeError(err.Error())
		if permanent || temporary {
			markTypeTubeKeyDead(key, permanent, reason)
		}
	}

	if lastErr == nil {
		lastErr = errors.New("typetube: no usable keys")
	}
	return lastErr
}

// typeTubeDownloadWithKey runs one resolve+download with a single key. The
// SDK calls don't take a context, so they run in a goroutine: if ctx is
// canceled first (another platform won the race) this returns right away
// and the leftover file is removed once the SDK call finishes.
func typeTubeDownloadWithKey(
	ctx context.Context,
	key, input, path string,
) error {
	ctx, cancel := context.WithTimeout(ctx, typeTubeTimeout)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- fmt.Errorf("typetube sdk panic: %v", r)
			}
		}()

		client := typetube.NewClient(typetube.ClientOptions{
			APIKey:    key,
			Transport: "rpc",
		})
		defer client.Close()

		began := time.Now()
		media, err := client.Resolve(input, nil)
		gologging.Info(fmt.Sprintf("TypeTube resolve took %.1fs", time.Since(began).Seconds()))
		if err != nil {
			done <- fmt.Errorf("resolve: %w", err)
			return
		}

		began = time.Now()
		_, err = media.DownloadAudio(typetube.DownloadOptions{
			Output: path,
		})
		gologging.Info(fmt.Sprintf("TypeTube download took %.1fs", time.Since(began).Seconds()))
		if err != nil {
			done <- fmt.Errorf("download: %w", err)
			return
		}
		done <- nil
	}()

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		go func() {
			<-done
			os.Remove(path)
		}()
		return ctx.Err()
	}
}
