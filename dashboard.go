package main

import (
	"context"
	"crypto/hmac"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"sync"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

//go:embed dashboard
var dashboardFiles embed.FS

//go:embed client/tinrat.js
var clientScript []byte

const (
	loginCookie = "tinrat"
	loginTime   = 12 * time.Hour
	showFolders = 200
)

var started = time.Now()

// dashboard serves the admin address: /health and /metrics for everyone, the rest after a login.
type dashboard struct {
	db        *DB
	secret    []byte
	password  string // "" turns the dashboard off
	dir       string
	backups   string // "" if there are none
	keep      int
	backupNow chan chan error

	loggingIn sync.Mutex
}

func (d *dashboard) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", d.db.admin)
	mux.HandleFunc("/metrics", d.db.admin)
	if d.password == "" {
		mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "Set TINRAT_ADMIN_PASSWORD to turn the dashboard on.", http.StatusNotFound)
		})
		return mux
	}
	files, err := fs.Sub(dashboardFiles, "dashboard")
	if err != nil {
		panic(err)
	}
	mux.Handle("/", http.FileServerFS(files))
	mux.HandleFunc("GET /tinrat.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript")
		w.Write(clientScript)
	})
	mux.Handle("GET /db", &server{d.db, d.secret}) // asks for a token by itself
	mux.HandleFunc("POST /login", d.login)
	mux.HandleFunc("POST /logout", func(w http.ResponseWriter, r *http.Request) { setLogin(w, "", -1) })
	mux.HandleFunc("GET /api/token", d.private(d.token))
	mux.HandleFunc("GET /api/activity", d.private(d.activity))
	mux.HandleFunc("GET /api/samples", d.private(d.samples))
	mux.HandleFunc("GET /api/folders", d.private(d.folders))
	mux.HandleFunc("GET /api/server", d.private(d.server))
	mux.HandleFunc("POST /api/backup", d.private(d.backup))

	// SameSite cookies are sent from every port of localhost, so they don't stop other local sites.
	protected := http.NewCrossOriginProtection().Handler(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-cache")
		protected.ServeHTTP(w, r)
	})
}

// key signs logins. It isn't the secret, so a token for a user of the app is no login,
// and a new password ends every login.
func (d *dashboard) key() []byte { return sign(d.secret, "dashboard "+d.password) }

func (d *dashboard) login(w http.ResponseWriter, r *http.Request) {
	// One at a time, and a wrong password takes a second, so nobody can try many.
	d.loggingIn.Lock()
	defer d.loggingIn.Unlock()
	if !hmac.Equal([]byte(r.FormValue("password")), []byte(d.password)) {
		time.Sleep(time.Second)
		http.Error(w, "Wrong password", http.StatusUnauthorized)
		return
	}
	t := Token{User: "dashboard", Expires: time.Now().Add(loginTime)}
	setLogin(w, newToken(d.key(), t), int(loginTime.Seconds()))
}

func setLogin(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: loginCookie, Value: value, Path: "/", MaxAge: maxAge, HttpOnly: true, SameSite: http.SameSiteStrictMode,
	})
}

func newToken(key []byte, t Token) string {
	text, err := json.Marshal(t)
	if err != nil {
		panic(err)
	}
	body := base64.RawURLEncoding.EncodeToString(text)
	return body + "." + base64.RawURLEncoding.EncodeToString(sign(key, body))
}

// private answers with the JSON of what f returns, if the client is logged in.
func (d *dashboard) private(f func(*http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		login, err := r.Cookie(loginCookie)
		if err != nil {
			http.Error(w, "Log in first", http.StatusUnauthorized)
			return
		}
		t, err := parseToken(d.key(), login.Value)
		if err != nil || !time.Now().Before(t.Expires) {
			http.Error(w, "Log in first", http.StatusUnauthorized)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), adminTime)
		defer cancel()
		answer, err := f(r.WithContext(ctx))
		if errors.Is(err, context.DeadlineExceeded) {
			http.Error(w, "the writer doesn't answer", http.StatusServiceUnavailable)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(answer)
	}
}

// token lets the page read the database the way every client does.
func (d *dashboard) token(*http.Request) (any, error) {
	return newToken(d.secret, Token{User: "dashboard", Read: []string{"/"}, Expires: time.Now().Add(15 * time.Minute)}), nil
}

func (d *dashboard) activity(r *http.Request) (any, error) { return d.db.activityView(r.Context()) }

func (d *dashboard) samples(r *http.Request) (any, error) {
	after, _ := strconv.ParseInt(r.FormValue("after"), 10, 64)
	return d.db.activity.samplesAfter(after), nil
}

// folders lists the folders that a pattern with a * matches.
func (d *dashboard) folders(r *http.Request) (any, error) {
	for _, f := range d.db.folders {
		if f.pattern == r.FormValue("pattern") {
			return d.db.dirs(f, r.FormValue("after"), showFolders)
		}
	}
	return nil, errors.New("no such folder in the schema")
}

// dirs returns the folders that match the pattern and have cards, in order, from the one after the given one.
func (db *DB) dirs(f *folder, from string, limit int) ([]string, error) {
	lo, hi := f.keys()
	data, err := db.pebble.NewIter(&pebble.IterOptions{LowerBound: []byte(lo), UpperBound: []byte(hi)})
	if err != nil {
		return nil, err
	}
	defer data.Close()
	if from != "" {
		lo = after("d" + from + "/")
	}
	dirs := []string{}
	for ok := data.SeekGE([]byte(lo)); ok && len(dirs) < limit; {
		p, err := db.place(string(data.Key()[1:]))
		if err != nil || p.card == "" {
			ok = data.Next() // left from an older schema
			continue
		}
		if p.folder == f {
			dirs = append(dirs, p.dir)
		}
		ok = data.SeekGE([]byte(after("d" + p.dir + "/")))
	}
	return dirs, data.Error()
}

type indexView struct {
	Fields []string `json:"fields"`
	Ready  bool     `json:"ready"`
	Built  float64  `json:"built"` // from 0 to 1, by bytes read
	Size   uint64   `json:"size"`
}

type folderView struct {
	Pattern string      `json:"pattern"`
	Size    uint64      `json:"size"` // of everything up to the first *
	Indexes []indexView `json:"indexes"`
}

type serverView struct {
	Version  string       `json:"version"`
	Go       string       `json:"go"`
	Started  time.Time    `json:"started"`
	Revision uint64       `json:"revision"`
	Memory   uint64       `json:"memory"`
	Dir      string       `json:"dir"`
	Disk     uint64       `json:"disk"`
	Folders  []folderView `json:"folders"`
	Backups  []time.Time  `json:"backups"` // newest first, null if they are off
	BackupTo string       `json:"backupTo"`
	Keep     int          `json:"keep"`
}

func (d *dashboard) server(r *http.Request) (any, error) {
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	v := serverView{
		Go: runtime.Version(), Started: started, Memory: memory.Sys - memory.HeapReleased,
		Dir: d.dir, Disk: d.db.pebble.Metrics().DiskSpaceUsage(), BackupTo: d.backups, Keep: d.keep,
	}
	if build, ok := debug.ReadBuildInfo(); ok {
		v.Version = build.Main.Version
	}
	if err := d.db.ask(r.Context(), func(rev uint64) { v.Revision = rev }); err != nil {
		return nil, err
	}
	for _, f := range d.db.folders {
		lo, hi := f.keys()
		folder := folderView{Pattern: f.pattern, Size: d.db.size(lo, hi), Indexes: []indexView{}}
		for _, x := range f.indexes {
			prefix := "i/" + strconv.Itoa(x.number) + "/"
			view := indexView{Fields: x.fields, Ready: x.ready.Load(), Size: d.db.size(prefix, after(prefix))}
			if built := x.built.Load(); view.Ready || built != nil && *built == "" {
				view.Built = 1
			} else if built != nil && folder.Size > 0 {
				view.Built = float64(d.db.size(lo, *built)) / float64(folder.Size)
			}
			folder.Indexes = append(folder.Indexes, view)
		}
		v.Folders = append(v.Folders, folder)
	}
	if d.backups != "" {
		var err error
		if v.Backups, err = finishedBackups(d.backups); err != nil {
			return nil, err
		}
	}
	return v, nil
}

// size is what the keys take on disk. Saves of the last moments aren't in it yet.
func (db *DB) size(from, to string) uint64 {
	n, err := db.pebble.EstimateDiskUsage([]byte(from), []byte(to))
	if err != nil {
		die(err)
	}
	return n
}

// finishedBackups lists the backups, newest first. It leaves unfinished ones alone, because one may be running.
func finishedBackups(dir string) ([]time.Time, error) {
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	times := []time.Time{}
	for i := len(entries) - 1; i >= 0; i-- {
		if t, err := time.Parse(backupName, entries[i].Name()); err == nil && entries[i].IsDir() {
			times = append(times, t)
		}
	}
	return times, nil
}

func (d *dashboard) backup(r *http.Request) (any, error) {
	if d.backups == "" {
		return nil, errors.New("start Tinrat with -backups to turn them on")
	}
	finished := make(chan error, 1)
	select {
	case d.backupNow <- finished:
	case <-r.Context().Done():
		return nil, errors.New("another backup is still running")
	}
	return nil, <-finished
}
