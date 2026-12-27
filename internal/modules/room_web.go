package modules

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Laky-64/gologging"
	tg "github.com/amarnathcjd/gogram/telegram"

	"main/internal/config"
	"main/internal/core"
	"main/internal/platforms"
)

// The Room is a Mini App player with its own queue, separate from the VC.
// State is in memory: after a restart, run /room on again.

type roomSong struct {
	Key, Title, Path, By string
	ByID                 int64
	Dur                  int
	Source, Art          string
}

type musicRoom struct {
	queue    []*roomSong // queue[0] is playing; Path == "" while downloading
	started  time.Time
	seen     map[int64]time.Time
	msgID    int32
	lastText string
	lastEdit time.Time
	x        *roomExtraState
	open     bool // group message controls expanded
	hidden   bool // group message closed by a member
	history  []*roomSong
	pausedAt time.Time
	votes    map[int64]bool
	names    map[int64]string
	emoji    string
	emojiSeq int
}

var (
	roomMu sync.Mutex
	rooms  = map[int64]*musicRoom{}
)

// ROOM_APP_LINK is the Mini App link from BotFather, e.g. https://t.me/YourBot/room
func roomLink(chatID int64) string {
	return os.Getenv("ROOM_APP_LINK") + "?startapp=" + strconv.FormatInt(chatID, 10)
}

func init() {
	core.RoomURL = func(chatID int64) string {
		roomMu.Lock()
		defer roomMu.Unlock()
		if rooms[chatID] == nil {
			return ""
		}
		return roomLink(chatID)
	}
}

func roomCommandHandler(m *tg.NewMessage) error {
	chatID := m.ChannelID()
	args := strings.Fields(strings.ToLower(m.Text()))
	arg := ""
	if len(args) > 1 {
		arg = args[1]
	}
	switch arg {
	case "on":
		if os.Getenv("ROOM_APP_LINK") == "" {
			m.Reply("ROOM_APP_LINK is not set.")
			break
		}
		roomMu.Lock()
		if rooms[chatID] == nil {
			rooms[chatID] = &musicRoom{seen: map[int64]time.Time{}, names: map[int64]string{}, votes: map[int64]bool{}}
		}
		rooms[chatID].hidden, rooms[chatID].msgID, rooms[chatID].lastText = false, 0, ""
		roomMu.Unlock()
		announceRoom(chatID)
	case "off":
		roomMu.Lock()
		r := rooms[chatID]
		delete(rooms, chatID)
		roomMu.Unlock()
		if r != nil && r.msgID != 0 {
			core.Bot.EditMessage(chatID, r.msgID, "Room is closed.")
		}
		m.Reply("Room is off.")
	default:
		m.Reply("Use: /room on  or  /room off")
	}
	return tg.ErrEndGroup
}

// shortTitle cuts YouTube decorations: "DAKU | Singer | New Song" -> "DAKU".
func shortTitle(t string) string {
	if i := strings.IndexAny(t, "|([{"); i > 2 {
		t = t[:i]
	}
	t = strings.TrimRight(strings.TrimSpace(t), " -:")
	if r := []rune(t); len(r) > 40 {
		t = string(r[:40]) + "…"
	}
	return t
}

// next moves to the following song. Caller holds roomMu.
func (r *musicRoom) next() {
	if len(r.queue) == 0 {
		return
	}
	r.history = append(r.history, r.queue[0])
	if len(r.history) > 10 {
		r.history = r.history[1:]
	}
	r.queue = r.queue[1:]
	r.started, r.pausedAt, r.votes = time.Time{}, time.Time{}, map[int64]bool{}
}

func (r *musicRoom) position() float64 {
	if r.started.IsZero() {
		return 0
	}
	if !r.pausedAt.IsZero() {
		return r.pausedAt.Sub(r.started).Seconds()
	}
	return time.Since(r.started).Seconds()
}

// advance drops finished songs. Caller holds roomMu.
func (r *musicRoom) advance() {
	defer r.idle()
	for len(r.queue) > 0 && r.queue[0].Path != "" {
		if r.started.IsZero() {
			r.started = time.Now()
		}
		if r.position() < float64(r.queue[0].Dur) {
			return
		}
		r.next()
	}
}

func (r *musicRoom) listeners() int {
	for id, at := range r.seen {
		if time.Since(at) > 10*time.Second {
			delete(r.seen, id)
		}
	}
	return len(r.seen)
}

// announceRoom keeps ONE group message up to date instead of sending many.
func announceRoom(chatID int64) {
	roomMu.Lock()
	r := rooms[chatID]
	if r == nil || r.hidden {
		roomMu.Unlock()
		return
	}
	r.advance()
	text := "🎧 —— <b>Bruce Music · Room</b> —— 🎧"
	if len(r.queue) > 0 {
		s := r.queue[0]
		text += fmt.Sprintf("\n\n<b>▸ %s</b>\n\n<pre>┌ Duration   %d:%02d\n├ Platform   %s\n└ For        %s</pre>",
			html.EscapeString(s.Title), s.Dur/60, s.Dur%60, html.EscapeString(s.Source), html.EscapeString(s.By))
	}
	label := "After Hours"
	if n := r.listeners(); n > 0 {
		label += fmt.Sprintf(" · %d listening", n)
	}
	// Row 1: open the Room, and show or hide the controls.
	toggle := "Controls"
	if r.open {
		toggle = "Hide"
	}
	kb := tg.NewKeyboard().AddRow(tg.Button.URL(label, roomLink(chatID)), tg.Button.Data(toggle, "rm:toggle"))
	state := text + label + toggle
	if r.open {
		pct := 0
		if len(r.queue) > 0 && r.queue[0].Dur > 0 {
			pct = min(100, int(r.position())*100/r.queue[0].Dur)
		}
		bar := strings.Repeat("▰", pct/10) + strings.Repeat("▱", 10-pct/10) + fmt.Sprintf(" %d%%", pct)
		pause := "PAUSE"
		if !r.pausedAt.IsZero() {
			pause = "RESUME"
		}
		kb.AddRow(tg.Button.Data(bar, "rm:bar"))
		kb.AddRow(tg.Button.Data(pause, "rm:pause"), tg.Button.Data("SKIP", "rm:skip"))
		kb.AddRow(tg.Button.Data("Close", "rm:close"))
		state += bar + pause
	}
	msgID, changed := r.msgID, state != r.lastText
	r.lastText, r.lastEdit = state, time.Now()
	roomMu.Unlock()
	if !changed {
		return
	}

	opts := &tg.SendOptions{
		ParseMode:   "HTML",
		ReplyMarkup: kb.Build(),
	}
	if msgID != 0 {
		if _, err := core.Bot.EditMessage(chatID, msgID, text, opts); err == nil {
			return
		}
	}
	msg, err := core.Bot.SendMessage(chatID, text, opts)
	if err != nil {
		gologging.Error("Room message failed: " + err.Error())
		return
	}
	roomMu.Lock()
	r.msgID = msg.ID
	roomMu.Unlock()
}

// roomButtonHandler handles the buttons under the Room group message.
func roomButtonHandler(cb *tg.CallbackQuery) error {
	chatID, userID := cb.ChannelID(), cb.Sender.ID
	action := strings.TrimPrefix(cb.DataString(), "rm:")
	admin := false
	if action == "pause" || action == "skip" || action == "close" {
		_, admin = roomMember(chatID, userID)
	}

	roomMu.Lock()
	r := rooms[chatID]
	if r == nil {
		roomMu.Unlock()
		cb.Answer("Room is off")
		return tg.ErrEndGroup
	}
	r.advance()
	owner := admin || (len(r.queue) > 0 && r.queue[0].ByID == userID)
	answer, remove := "", int32(0)
	switch action {
	case "toggle":
		r.open = !r.open
	case "pause", "skip", "close":
		switch {
		case !owner:
			answer = "Only admins or whoever added the song"
		case action == "skip":
			r.next()
		case action == "close":
			r.hidden, r.open, remove = true, false, r.msgID
			r.msgID, r.lastText = 0, ""
		case r.pausedAt.IsZero():
			r.pausedAt = time.Now()
		default:
			r.started = r.started.Add(time.Since(r.pausedAt))
			r.pausedAt = time.Time{}
		}
	}
	roomMu.Unlock()

	cb.Answer(answer)
	if remove != 0 {
		cb.Delete()
	} else {
		announceRoom(chatID)
	}
	return tg.ErrEndGroup
}

// roomAuth checks Telegram's signature on the Mini App's initData.
func roomAuth(initData string) (chatID, userID int64, name string, ok bool) {
	v, err := url.ParseQuery(initData)
	if err != nil {
		return
	}
	given := v.Get("hash")
	v.Del("hash")
	pairs := []string{}
	for k := range v {
		pairs = append(pairs, k+"="+v.Get(k))
	}
	sort.Strings(pairs)
	sign := func(key, data []byte) []byte {
		h := hmac.New(sha256.New, key)
		h.Write(data)
		return h.Sum(nil)
	}
	secret := sign([]byte("WebAppData"), []byte(config.Token))
	want := hex.EncodeToString(sign(secret, []byte(strings.Join(pairs, "\n"))))
	at, _ := strconv.ParseInt(v.Get("auth_date"), 10, 64)
	if !hmac.Equal([]byte(want), []byte(given)) || time.Since(time.Unix(at, 0)) > 24*time.Hour {
		return
	}
	var u struct {
		ID   int64  `json:"id"`
		Name string `json:"first_name"`
	}
	json.Unmarshal([]byte(v.Get("user")), &u)
	chatID, err = strconv.ParseInt(v.Get("start_param"), 10, 64)
	return chatID, u.ID, u.Name, err == nil && u.ID != 0
}

func roomMember(chatID, userID int64) (member, admin bool) {
	p, err := core.Bot.GetChatMember(chatID, userID)
	if err != nil || p == nil {
		return false, false
	}
	s := string(p.Status)
	return s != "left" && s != "kicked", p.Status == tg.Admin || p.Status == tg.Creator
}

func roomAPI(w http.ResponseWriter, req *http.Request) {
	chatID, userID, name, ok := roomAuth(req.Header.Get("X-Init-Data"))
	if !ok {
		http.Error(w, "Open the Room from Telegram", http.StatusUnauthorized)
		return
	}
	roomMu.Lock()
	r := rooms[chatID]
	known := false
	if r != nil {
		_, known = r.seen[userID]
	}
	roomMu.Unlock()
	if r == nil {
		http.Error(w, "Room is off", http.StatusNotFound)
		return
	}
	do := req.URL.Query().Get("do")
	admin := false
	// Membership is checked when someone joins and on every action.
	if !known || do != "" {
		var member bool
		if member, admin = roomMember(chatID, userID); !member {
			http.Error(w, "Members only", http.StatusForbidden)
			return
		}
	}

	switch {
	case do == "add" && req.Method == http.MethodPost:
		q := strings.TrimSpace(req.FormValue("q"))
		if q == "" || len(q) > 100 {
			http.Error(w, "Type a song name", http.StatusBadRequest)
			return
		}
		if err := roomAdd(chatID, r, q, name, userID); err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
	case do != "" && req.Method == http.MethodPost:
		roomMu.Lock()
		owner := admin || (len(r.queue) > 0 && r.queue[0].ByID == userID)
		denied := ""
		switch do {
		case "skip":
			// Admin or the person who added it skips at once; others vote.
			r.votes[userID] = true
			if owner || len(r.votes) > r.listeners()/2 {
				r.next()
			}
		case "pause":
			if !owner {
				denied = "Only admins or whoever added it can pause"
			} else if r.pausedAt.IsZero() {
				r.pausedAt = time.Now()
			} else {
				r.started = r.started.Add(time.Since(r.pausedAt))
				r.pausedAt = time.Time{}
			}
		case "prev":
			if !owner {
				denied = "Only admins or whoever added it can go back"
				break
			}
			// Go to the previous song, or restart this one.
			if n := len(r.history); n > 0 {
				r.queue = append([]*roomSong{r.history[n-1]}, r.queue...)
				r.history = r.history[:n-1]
			}
			r.started, r.pausedAt, r.votes = time.Time{}, time.Time{}, map[int64]bool{}
		case "react":
			switch e := req.URL.Query().Get("e"); e {
			case "🔥", "❤️", "👏", "😍":
				r.emoji, r.emojiSeq = e, r.emojiSeq+1
			}
		}
		roomMu.Unlock()
		if denied != "" {
			http.Error(w, denied, http.StatusForbidden)
			return
		}
	}

	roomMu.Lock()
	r.seen[userID] = time.Now()
	r.names[userID] = name
	r.advance()
	out := map[string]any{"listeners": r.listeners()}
	list := []map[string]string{}
	for _, s := range r.queue {
		list = append(list, map[string]string{"title": s.Title, "by": s.By})
	}
	out["queue"] = list
	who := []string{}
	for id := range r.seen {
		if n := []rune(r.names[id]); len(n) > 0 && len(who) < 5 {
			who = append(who, string(n[:1]))
		}
	}
	sort.Strings(who)
	out["who"], out["votes"], out["need"] = who, len(r.votes), r.listeners()/2+1
	out["emoji"], out["seq"], out["paused"] = r.emoji, r.emojiSeq, !r.pausedAt.IsZero()
	if len(r.queue) > 0 && r.queue[0].Path != "" {
		out["key"] = r.queue[0].Key
		out["pos"] = r.position()
		out["art"] = r.queue[0].Art
		out["dur"] = r.queue[0].Dur
	}
	stale := time.Since(r.lastEdit) > 20*time.Second
	roomMu.Unlock()
	if stale || do != "" {
		go announceRoom(chatID)
	}
	json.NewEncoder(w).Encode(out)
}

func roomAdd(chatID int64, r *musicRoom, q, by string, byID int64) error {
	b := make([]byte, 16)
	rand.Read(b)
	song := &roomSong{Key: hex.EncodeToString(b), Title: q, By: by, ByID: byID}

	// Take the queue place first, so order follows request time.
	roomMu.Lock()
	if len(r.queue) >= 20 {
		roomMu.Unlock()
		return fmt.Errorf("Queue is full")
	}
	r.queue = append(r.queue, song)
	r.hidden = false
	roomMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	path, title, dur := "", "", 0
	tracks, err := platforms.SearchQuery(q, false)
	if err == nil && len(tracks) > 0 {
		title, dur = tracks[0].Title, tracks[0].Duration
		song.Source, song.Art = string(tracks[0].Source), tracks[0].Artwork
		path, err = platforms.Download(ctx, tracks[0], nil)
	}

	roomMu.Lock()
	defer roomMu.Unlock()
	if err != nil || path == "" {
		for i, s := range r.queue {
			if s == song {
				r.queue = append(r.queue[:i], r.queue[i+1:]...)
				break
			}
		}
		return fmt.Errorf("Could not get that song")
	}
	if dur <= 0 {
		dur = 600
	}
	song.Path, song.Title, song.Dur = path, shortTitle(title), dur
	r.extra().dj[by]++
	return nil
}

func roomAudio(w http.ResponseWriter, req *http.Request) {
	key, path := req.URL.Query().Get("k"), ""
	roomMu.Lock()
	for _, r := range rooms {
		for _, s := range r.queue {
			if s.Key == key {
				path = s.Path
			}
		}
	}
	roomMu.Unlock()
	if path == "" {
		http.NotFound(w, req)
		return
	}
	http.ServeFile(w, req, path)
}

// RegisterRoom adds the Room routes to the bot's HTTP server.
func RegisterRoom(mux *http.ServeMux) {
	mux.HandleFunc("/room", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(roomPage))
	})
	mux.HandleFunc("/room/api", roomAPI)
	mux.HandleFunc("/room/audio", roomAudio)
	mux.HandleFunc("/room/extra", roomExtra)
}

const roomPage = `<!doctype html>
<meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<script src="https://telegram.org/js/telegram-web-app.js"></script>
<link href="https://fonts.googleapis.com/css2?family=Caveat:wght@700&family=Space+Grotesk:wght@400;700&display=swap" rel="stylesheet">
<style>
body{margin:0;padding:22px 24px;background:#1f1d24;color:#e6decd;font-family:'Space Grotesk',sans-serif}
header{display:flex;justify-content:space-between;align-items:center;font-size:22px;font-weight:700}
.air{padding:8px 14px;border-radius:20px;background:#141218;font-size:12px}
.tape{margin:20px 0;padding:18px;border-radius:22px;background:#5f7f7c;color:#141218;border:3px solid #141218;box-shadow:0 10px 0 #141218}
h2{margin:0;padding:10px 16px;border-radius:10px;background:#d8cfbb;font:700 34px 'Caveat',cursive;white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
.win{position:relative;margin:18px 16px;height:100px;border-radius:50px;background:#141218;display:flex;justify-content:space-between;align-items:center;padding:0 18px}
.win:after{content:"";position:absolute;left:50%;top:47px;width:60px;height:6px;margin-left:-30px;background:#bfa478}
.reel{width:66px;height:66px;box-sizing:border-box;border-radius:50%;background:#d8cfbb;border:8px dashed #141218;outline:3px solid #d8cfbb}
.on .reel{animation:spin 8s linear infinite}@keyframes spin{to{transform:rotate(360deg)}}
.side{display:flex;justify-content:space-between;font-size:12px;font-weight:700}
.bar{height:16px;border:3px solid #141218;border-radius:10px;background:#2a2731}#f{height:16px;width:0;border-radius:8px;background:#bfa478}
.time{display:flex;justify-content:space-between;margin-top:8px;font-size:13px;font-weight:700}
.row{display:flex;gap:12px;margin:18px 0 24px}
.row button{flex:1;height:72px;border:3px solid #141218;border-radius:14px;background:#d8cfbb;color:#141218;box-shadow:0 6px 0 #141218;font:700 16px 'Space Grotesk',sans-serif}
.row #j{flex:1.3;background:#bfa478}
#q,#a{width:100%;box-sizing:border-box;min-height:48px;border-radius:22px;border:1px solid #4a4553;background:#2a2731;color:#e6decd;font:inherit;padding:0 16px}
#a{margin-top:10px}.who{display:flex;align-items:center;gap:10px;margin-bottom:14px}#w{display:flex}
#w b{width:36px;height:36px;border-radius:50%;background:#bfa478;color:#141218;display:flex;align-items:center;justify-content:center;margin-right:-8px;border:2px solid #1f1d24}
.who small{flex:1;margin-left:8px}#vote{font-size:13px;border:1px solid #4a4553;border-radius:22px;padding:10px 14px}
.fx{display:flex;justify-content:space-between;margin-bottom:18px}.fx button{width:76px;height:44px;border-radius:22px;border:1px solid #4a4553;background:#2a2731;font-size:20px}
.fly{position:fixed;bottom:80px;font-size:44px;animation:fly 2s ease-out forwards}@keyframes fly{to{transform:translateY(-300px);opacity:0}}small{color:#bfa478;font-size:11px}li{padding:8px 0}
#art{display:none;width:100%;height:150px;object-fit:cover;border-radius:10px;margin-bottom:12px}
.more{display:grid;grid-template-columns:1fr 1fr 1fr;gap:8px;margin:18px 0}
.more button,#x button{min-height:44px;border-radius:14px;border:1px solid #4a4553;background:#2a2731;color:#e6decd;font:inherit;margin:4px 4px 0 0;padding:0 12px}
#x{white-space:pre-wrap;line-height:1.5}#x input{width:100%;box-sizing:border-box;min-height:44px;margin-top:8px}
</style>
<header><span>AFTER HOURS</span><span class="air">ON AIR · <span id="n">0</span></span></header>
<div class="tape" id="c"><img id="art" alt=""><h2 id="t">Nothing playing</h2><div class="win"><div class="reel"></div><div class="reel"></div></div><div class="side"><span>SIDE A</span><span id="by"></span></div></div>
<div class="bar"><div id="f"></div></div>
<div class="time"><span id="e">0:00</span><span id="d">0:00</span></div>
<div class="row"><button id="v" aria-label="Previous">⏮</button><button id="j" aria-label="Play">▶</button><button id="s" aria-label="Next">⏭</button></div>
<div class="who"><div id="w"></div><small id="who"></small><span id="vote"></span></div>
<div class="fx"><button>🔥</button><button>❤️</button><button>👏</button><button>😍</button></div>
<small>ADD A SONG</small><input id="q" maxlength="100" placeholder="Type a song name…"><button id="a">Add song</button>
<p id="m"></p><div class="more"><button data-x="lyrics">Lyrics</button><button data-x="fav">★ Save</button><button data-x="favs">Favourites</button><button data-x="recent">Recent</button><button data-x="top">Top DJ</button><button data-x="auto">Autoplay</button><button data-x="sleep">Sleep 30m</button><button data-x="people">Chat</button></div><div id="x"></div><small>NEXT TAPE</small><ol id="l"></ol>
<audio id="p"></audio>
<script>
const tg=Telegram.WebApp,$=id=>document.getElementById(id),p=$('p');
let key='',pos=0,at=0,dur=0,joined=false,paused=false,seq=-1;
tg.ready();tg.expand();
async function call(act,body){
  const r=await fetch('/room/api'+(act?'?do='+act:''),{method:act?'POST':'GET',headers:{'X-Init-Data':tg.initData},body});
  if(!r.ok){$('m').textContent=await r.text();return}
  const d=await r.json();
  $('n').textContent=d.listeners;
  $('w').replaceChildren(...d.who.map(x=>{const b=document.createElement('b');b.textContent=x;return b}));
  $('who').textContent=d.listeners+' listening';
  $('vote').textContent='Skip vote '+d.votes+'/'+d.need;
  if(seq>=0&&d.seq>seq){const f=document.createElement('div');f.className='fly';f.textContent=d.emoji;f.style.left=20+Math.random()*60+'%';document.body.append(f);setTimeout(()=>f.remove(),2000)}
  seq=d.seq;
  $('by').textContent=d.queue.length?'Added by '+d.queue[0].by:'';
  $('t').textContent=d.queue.length?d.queue[0].title:'Nothing playing';
  $('l').replaceChildren(...d.queue.slice(1).map(s=>{const li=document.createElement('li');li.textContent=s.title+' · '+s.by;return li}));
  if(!d.key){key='';p.pause();return}
  $('art').src=d.art||'';$('art').style.display=d.art?'block':'none';
  pos=d.pos;at=Date.now();dur=d.dur;paused=d.paused;
  if(paused)p.pause();else if(joined&&d.key===key&&p.paused)sync();
  icon();
  if(d.key!==key){key=d.key;p.src='/room/audio?k='+key;sync();if(paused)p.pause()}
  else if(joined&&Math.abs(p.currentTime-now())>3)sync();
}
const now=()=>pos+(paused?0:(Date.now()-at)/1000);
const icon=()=>$('j').textContent=joined&&!paused&&!p.muted?'⏸':'▶';
function sync(){
  if(!joined||!key||paused)return;
  const go=()=>{p.currentTime=now();p.play().catch(()=>{joined=false;icon()})};
  p.readyState?go():p.addEventListener('loadedmetadata',go,{once:true});
}
// First tap joins. After that it pauses for everyone if you may,
// otherwise it only mutes your own phone.
$('j').onclick=async()=>{
  if(!joined){joined=true;p.play().catch(()=>{});sync()}
  else if(p.muted)p.muted=false;
  else{const was=$('m').textContent='';await call('pause');if($('m').textContent!==was){p.muted=true;$('m').textContent='Muted on your phone'}}
  icon();
};
$('s').onclick=()=>call('skip');$('v').onclick=()=>call('prev');
document.querySelectorAll('.fx button').forEach(b=>b.onclick=()=>call('react&e='+encodeURIComponent(b.textContent)));
$('a').onclick=async()=>{
  const q=$('q').value.trim();if(!q)return;
  $('a').disabled=true;$('m').textContent='Adding…';
  await call('add',new URLSearchParams({q}));
  $('a').disabled=false;$('q').value='';
  if($('m').textContent==='Adding…')$('m').textContent='';
};
call();setInterval(call,4000);
async function extra(data){
  const r=await fetch('/room/extra',{method:'POST',headers:{'X-Init-Data':tg.initData},body:new URLSearchParams(data)});
  return r.ok?r.json():{lines:[await r.text()],people:[]};
}
let peer=null;
const btn=(t,f)=>{const b=document.createElement('button');b.textContent=t;b.onclick=f;return b};
const text=a=>{const d=document.createElement('div');d.textContent=a.join('\n')||'Nothing yet';return d};
async function show(what){
  peer=null;const d=await extra({do:what});
  if(what!=='people'){$('x').replaceChildren(text(d.lines||[]));return}
  $('x').replaceChildren(...(d.people||[]).map(u=>btn(u.name+' · '+u.status,async()=>{
    if(u.status==='Open chat')return openChat(u);
    if(u.status!=='Invite sent'){await extra({do:u.status==='Accept'?'accept':'invite',to:u.id});show('people')}
  })));
  if(!d.people||!d.people.length)$('x').textContent='No one else is here';
}
async function openChat(u){
  peer=u.id;
  const log=text([]),inp=document.createElement('input');inp.placeholder='Message '+u.name;inp.maxLength=300;
  const load=async(data)=>{const d=await extra(data||{do:'chat',to:u.id});log.textContent=(d.lines||[]).join('\n')};
  const stop=async what=>{await extra({do:what,to:u.id});show('people')};
  $('x').replaceChildren(text(['Private chat with '+u.name]),log,inp,
    btn('Send',()=>{load({do:'send',to:u.id,text:inp.value});inp.value=''}),btn('Block',()=>stop('block')),btn('Report',()=>stop('report')));
  load();
  const t=setInterval(()=>peer===u.id?load():clearInterval(t),4000);
}
document.querySelectorAll('.more button').forEach(b=>b.onclick=()=>show(b.dataset.x));
setInterval(()=>{
  $('f').style.width=(key&&dur?Math.min(100,now()/dur*100):0)+'%';
  $('c').classList.toggle('on',!!key);
  const fmt=x=>Math.floor(x/60)+':'+String(Math.floor(x%60)).padStart(2,'0');
  $('e').textContent=fmt(key?Math.min(now(),dur):0);$('d').textContent=fmt(key?dur:0);
},500);
</script>`
