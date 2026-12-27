package modules

import (
	"encoding/json"
	"fmt"
	"html"
	"math/rand/v2"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"main/internal/core"
)

// Extra Room features. All state is in memory and resets on restart.

type dmChat struct {
	From     int64 // who sent the invite
	Accepted bool
	Msgs     []string
}

type roomExtraState struct {
	auto    bool
	sleepAt time.Time
	favs    map[int64][]string
	dj      map[string]int
	chats   map[[2]int64]*dmChat
	blocked map[[2]int64]bool
}

// extra returns the room's extra state. Caller holds roomMu.
func (r *musicRoom) extra() *roomExtraState {
	if r.x == nil {
		r.x = &roomExtraState{
			favs: map[int64][]string{}, dj: map[string]int{},
			chats: map[[2]int64]*dmChat{}, blocked: map[[2]int64]bool{},
		}
	}
	return r.x
}

// idle runs sleep timer and autoplay. Caller holds roomMu.
func (r *musicRoom) idle() {
	x := r.extra()
	if !x.sleepAt.IsZero() && time.Now().After(x.sleepAt) {
		x.sleepAt, x.auto = time.Time{}, false
		if r.pausedAt.IsZero() && !r.started.IsZero() {
			r.pausedAt = time.Now()
		}
	}
	// Autoplay replays an earlier Room song, not the one that just ended.
	if x.auto && len(r.queue) == 0 && len(r.history) > 1 {
		s := *r.history[rand.IntN(len(r.history)-1)]
		s.By, s.ByID = "Autoplay", 0
		r.queue = append(r.queue, &s)
	}
}

func pairKey(a, b int64) [2]int64 {
	if a > b {
		a, b = b, a
	}
	return [2]int64{a, b}
}

func lyricsFor(title string) string {
	c := http.Client{Timeout: 10 * time.Second}
	res, err := c.Get("https://lrclib.net/api/search?q=" + url.QueryEscape(title))
	if err != nil {
		return "Lyrics not available right now"
	}
	defer res.Body.Close()
	var list []struct {
		Plain string `json:"plainLyrics"`
	}
	json.NewDecoder(res.Body).Decode(&list)
	for _, l := range list {
		if l.Plain != "" {
			return l.Plain
		}
	}
	return "Lyrics not found"
}

func roomExtra(w http.ResponseWriter, req *http.Request) {
	chatID, me, name, ok := roomAuth(req.Header.Get("X-Init-Data"))
	if !ok || req.Method != http.MethodPost {
		http.Error(w, "Open the Room from Telegram", http.StatusUnauthorized)
		return
	}
	member, admin := roomMember(chatID, me)
	if !member {
		http.Error(w, "Members only", http.StatusForbidden)
		return
	}
	do := req.FormValue("do")
	to, _ := strconv.ParseInt(req.FormValue("to"), 10, 64)

	roomMu.Lock()
	r := rooms[chatID]
	if r == nil {
		roomMu.Unlock()
		http.Error(w, "Room is off", http.StatusNotFound)
		return
	}
	x := r.extra()
	title := ""
	if len(r.queue) > 0 {
		title = r.queue[0].Title
	}
	k := pairKey(me, to)
	c := x.chats[k]
	lines, people := []string{}, []map[string]any{}
	report := ""

	switch do {
	case "fav":
		if title != "" && !strings.Contains("\n"+strings.Join(x.favs[me], "\n")+"\n", "\n"+title+"\n") && len(x.favs[me]) < 50 {
			x.favs[me] = append(x.favs[me], title)
		}
		lines = x.favs[me]
	case "favs":
		lines = x.favs[me]
	case "recent":
		for i := len(r.history) - 1; i >= 0; i-- {
			lines = append(lines, r.history[i].Title)
		}
	case "top":
		for n, v := range x.dj {
			lines = append(lines, fmt.Sprintf("%03d songs · %s", v, n))
		}
		sort.Sort(sort.Reverse(sort.StringSlice(lines)))
	case "auto":
		if admin {
			x.auto = !x.auto
		}
		lines = []string{fmt.Sprintf("Autoplay is on: %v (admins can change)", x.auto)}
	case "sleep":
		if admin {
			x.sleepAt = time.Now().Add(30 * time.Minute)
			lines = []string{"Room will pause in 30 minutes"}
		} else {
			lines = []string{"Only admins can set the sleep timer"}
		}
	case "people":
		for id := range r.seen {
			if id == me || x.blocked[pairKey(me, id)] {
				continue
			}
			status := "Invite"
			if p := x.chats[pairKey(me, id)]; p != nil {
				switch {
				case p.Accepted:
					status = "Open chat"
				case p.From == me:
					status = "Invite sent"
				default:
					status = "Accept"
				}
			}
			people = append(people, map[string]any{"id": strconv.FormatInt(id, 10), "name": r.names[id], "status": status})
		}
	case "invite", "accept", "send", "chat", "block", "report":
		// Private chat opens only after the other person accepts.
		if _, here := r.seen[to]; to == me || x.blocked[k] || (!here && c == nil) {
			break
		}
		switch {
		case do == "invite" && c == nil:
			x.chats[k] = &dmChat{From: me}
		case do == "accept" && c != nil && c.From != me:
			c.Accepted = true
		case do == "send" && c != nil && c.Accepted:
			if t := strings.TrimSpace(req.FormValue("text")); t != "" && len(t) <= 300 {
				c.Msgs = append(c.Msgs, name+": "+t)
				if len(c.Msgs) > 30 {
					c.Msgs = c.Msgs[1:]
				}
			}
		case (do == "block" || do == "report") && c != nil:
			x.blocked[k] = true
			delete(x.chats, k)
			if do == "report" {
				report = fmt.Sprintf("⚠️ %s reported %s in the Room chat. Admins, please check.",
					html.EscapeString(name), html.EscapeString(r.names[to]))
			}
		}
		if c = x.chats[k]; c != nil && c.Accepted {
			lines = c.Msgs
		}
	}
	out, _ := json.Marshal(map[string]any{"lines": lines, "people": people, "title": title})
	roomMu.Unlock()

	if report != "" {
		core.Bot.SendMessage(chatID, report)
	}
	if do == "lyrics" {
		out, _ = json.Marshal(map[string]any{"lines": []string{lyricsFor(title)}})
	}
	w.Write(out)
}
