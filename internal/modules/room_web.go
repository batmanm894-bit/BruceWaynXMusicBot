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
}

type musicRoom struct {
	queue    []*roomSong // queue[0] is playing; Path == "" while downloading
	started  time.Time
	seen     map[int64]time.Time
	msgID    int32
	lastText string
	lastEdit time.Time
}

var (
	roomMu sync.Mutex
	rooms  = map[int64]*musicRoom{}
)

// ROOM_APP_LINK is the Mini App link from BotFather, e.g. https://t.me/YourBot/room
func roomLink(chatID int64) string {
	return os.Getenv("ROOM_APP_LINK") + "?startapp=" + strconv.FormatInt(chatID, 10)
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
			rooms[chatID] = &musicRoom{seen: map[int64]time.Time{}}
		}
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

// advance drops finished songs. Caller holds roomMu.
func (r *musicRoom) advance() {
	for len(r.queue) > 0 && r.queue[0].Path != "" {
		if r.started.IsZero() {
			r.started = time.Now()
		}
		if time.Since(r.started) < time.Duration(r.queue[0].Dur)*time.Second {
			return
		}
		r.queue, r.started = r.queue[1:], time.Time{}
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
	if r == nil {
		roomMu.Unlock()
		return
	}
	r.advance()
	text := "🎧 —— <b>Bruce Music · Room</b> —— 🎧"
	if len(r.queue) > 0 {
		s := r.queue[0]
		text += fmt.Sprintf("\n\n<b>▸ %s</b>\n\n<pre>┌ Duration   %d:%02d\n└ For        %s</pre>",
			html.EscapeString(s.Title), s.Dur/60, s.Dur%60, html.EscapeString(s.By))
	}
	label := "After Hours"
	if n := r.listeners(); n > 0 {
		label += fmt.Sprintf(" · %d listening", n)
	}
	msgID, changed := r.msgID, text+label != r.lastText
	r.lastText, r.lastEdit = text+label, time.Now()
	roomMu.Unlock()
	if !changed {
		return
	}

	opts := &tg.SendOptions{
		ParseMode:   "HTML",
		ReplyMarkup: tg.NewKeyboard().AddRow(tg.Button.URL(label, roomLink(chatID))).Build(),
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
	case do == "skip" && req.Method == http.MethodPost:
		roomMu.Lock()
		allowed := len(r.queue) > 0 && (admin || r.queue[0].ByID == userID)
		if allowed {
			r.queue, r.started = r.queue[1:], time.Time{}
		}
		roomMu.Unlock()
		if !allowed {
			http.Error(w, "Only admins or whoever added it can skip", http.StatusForbidden)
			return
		}
	}

	roomMu.Lock()
	r.seen[userID] = time.Now()
	r.advance()
	out := map[string]any{"listeners": r.listeners()}
	list := []map[string]string{}
	for _, s := range r.queue {
		list = append(list, map[string]string{"title": s.Title, "by": s.By})
	}
	out["queue"] = list
	if len(r.queue) > 0 && r.queue[0].Path != "" {
		out["key"] = r.queue[0].Key
		out["pos"] = time.Since(r.started).Seconds()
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
	roomMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	path, title, dur := "", "", 0
	tracks, err := platforms.SearchQuery(q, false)
	if err == nil && len(tracks) > 0 {
		title, dur = tracks[0].Title, tracks[0].Duration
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
	song.Path, song.Title, song.Dur = path, title, dur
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
}

const roomPage = `<!doctype html>
<meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<script src="https://telegram.org/js/telegram-web-app.js"></script>
<style>
body{margin:0;padding:24px;background:#1f1d24;color:#e6decd;font-family:sans-serif}
button,input{font:inherit;min-height:48px;border-radius:14px;border:1px solid #4a4553;background:#2a2731;color:#e6decd;padding:0 16px}
button{margin:4px 0;width:100%}input{width:100%;box-sizing:border-box}
h2{font-family:serif}li{padding:8px 0}small{color:#bfa478}
</style>
<small>AFTER HOURS · <span id="n">0</span> listening</small>
<h2 id="t">Nothing playing</h2>
<button id="j">Join</button><button id="s">Skip</button>
<input id="q" maxlength="100" placeholder="Type a song name"><button id="a">Add song</button>
<p id="m"></p><ol id="l"></ol>
<audio id="p"></audio>
<script>
const tg=Telegram.WebApp,$=id=>document.getElementById(id),p=$('p');
let key='',pos=0,at=0,joined=false;
tg.ready();tg.expand();
async function call(act,body){
  const r=await fetch('/room/api'+(act?'?do='+act:''),{method:act?'POST':'GET',headers:{'X-Init-Data':tg.initData},body});
  if(!r.ok){$('m').textContent=await r.text();return}
  const d=await r.json();
  $('n').textContent=d.listeners;
  $('t').textContent=d.queue.length?d.queue[0].title:'Nothing playing';
  $('l').replaceChildren(...d.queue.slice(1).map(s=>{const li=document.createElement('li');li.textContent=s.title+' · '+s.by;return li}));
  if(!d.key){key='';p.pause();return}
  pos=d.pos;at=Date.now();
  if(d.key!==key){key=d.key;p.src='/room/audio?k='+key;sync()}
  else if(joined&&Math.abs(p.currentTime-now())>3)sync();
}
const now=()=>pos+(Date.now()-at)/1000;
function sync(){
  if(!joined||!key)return;
  const go=()=>{p.currentTime=now();p.play().catch(()=>{joined=false;$('j').textContent='Join'})};
  p.readyState?go():p.addEventListener('loadedmetadata',go,{once:true});
}
$('j').onclick=()=>{joined=!joined;$('j').textContent=joined?'Mute':'Join';if(joined){p.play().catch(()=>{});sync()}else p.pause()};
$('s').onclick=()=>call('skip');
$('a').onclick=async()=>{
  const q=$('q').value.trim();if(!q)return;
  $('a').disabled=true;$('m').textContent='Adding…';
  await call('add',new URLSearchParams({q}));
  $('a').disabled=false;$('q').value='';
  if($('m').textContent==='Adding…')$('m').textContent='';
};
call();setInterval(call,4000);
</script>`
