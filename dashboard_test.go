package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
)

type browser struct {
	*testing.T
	*http.Client
	url string
}

func openDashboard(t *testing.T, d *dashboard) browser {
	d.secret, d.password = []byte(testSecret), "open sesame"
	s := httptest.NewServer(d.handler())
	t.Cleanup(s.Close)
	jar, _ := cookiejar.New(nil)
	return browser{t, &http.Client{Jar: jar}, s.URL}
}

func (b browser) login(password string) int {
	b.Helper()
	r, err := b.PostForm(b.url+"/login", url.Values{"password": {password}})
	if err != nil {
		b.Fatal(err)
	}
	r.Body.Close()
	return r.StatusCode
}

// ask decodes the answer into v, if there is one, and returns the status.
func (b browser) ask(method, path string, v any) int {
	b.Helper()
	q, err := http.NewRequest(method, b.url+path, nil)
	if err != nil {
		b.Fatal(err)
	}
	r, err := b.Do(q)
	if err != nil {
		b.Fatal(err)
	}
	defer r.Body.Close()
	if r.StatusCode == 200 && v != nil {
		if err := json.NewDecoder(r.Body).Decode(v); err != nil {
			b.Fatal(err)
		}
	}
	return r.StatusCode
}

func TestDashboardLogin(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)
	b := openDashboard(t, &dashboard{db: db})
	private := func(want int) {
		t.Helper()
		for _, path := range []string{"token", "activity", "samples", "folders?pattern=/messages/*", "server"} {
			if got := b.ask("GET", "/api/"+path, nil); got != want {
				t.Errorf("%s gives %d, want %d", path, got, want)
			}
		}
	}
	private(401)
	if got := b.ask("POST", "/api/backup", nil); got != 401 {
		t.Errorf("a backup without a login gives %d", got)
	}
	if got := b.login("wrong"); got != 401 {
		t.Errorf("a wrong password gives %d", got)
	}
	private(401)

	// A token that the app gave to a user is no login.
	home, _ := url.Parse(b.url)
	b.Jar.SetCookies(home, []*http.Cookie{{Name: loginCookie, Value: signed(Token{User: "dashboard", Read: []string{"/"}, Expires: time.Now().Add(time.Hour)})}})
	private(401)

	if got := b.login("open sesame"); got != 200 {
		t.Fatalf("the password gives %d", got)
	}
	private(200)
	for _, path := range []string{"/", "/style.css", "/tinrat.js", "/health", "/metrics"} {
		if got := b.ask("GET", path, nil); got != 200 {
			t.Errorf("%s gives %d", path, got)
		}
	}
	var text string
	b.ask("GET", "/api/token", &text)
	token, err := parseToken([]byte(testSecret), text)
	if err != nil || !allowed(token.Read, "/users") || allowed(token.Write, "/users") {
		t.Errorf("the page's token is %+v, %v", token, err)
	}
	b.ask("POST", "/logout", nil)
	private(401)
}

func TestDashboardRefusesOtherSites(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)
	b := openDashboard(t, &dashboard{db: db})
	b.login("open sesame")
	r, _ := http.NewRequest("POST", b.url+"/api/backup", nil)
	r.Header.Set("Sec-Fetch-Site", "same-site") // another port of localhost
	answer, err := b.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	answer.Body.Close()
	if answer.StatusCode != 403 {
		t.Errorf("another site gets %d", answer.StatusCode)
	}
}

func TestDashboardOff(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)
	h := (&dashboard{db: db}).handler()
	for path, want := range map[string]int{"/health": 200, "/metrics": 200, "/": 404, "/api/token": 404, "/db": 404} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != want {
			t.Errorf("%s gives %d without a password, want %d", path, w.Code, want)
		}
	}
}

func TestDashboardActivity(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	db.must(t, "set", "/users/leo", map[string]any{"city": "Paris", "age": 25})
	c := dial(t, db)
	all := []string{"/"}
	c.send(`{"id":1,"do":"hello","token":"` + signed(Token{User: "leo", Read: all, Write: all, Expires: time.Now().Add(time.Hour)}) + `"}`)
	c.want(`{"id":1,"ok":true,"rev":3,"user":"leo"}`)
	c.send(`{"id":2,"do":"watch","path":"/users","where":[["city","==","Paris"]],"sort":"age","desc":true,"limit":5}`)
	c.want(`{"id":2,"rev":3,"result":{"leo":{"age":25,"city":"Paris"}}}`)
	c.send(`{"id":3,"do":"update","path":"/users/leo","value":{"age":26}}`)
	for range 2 { // the reply and the update, in either order
		if _, _, err := c.ws.Read(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	db.sample(time.UnixMilli(1000))
	db.sample(time.UnixMilli(2000))

	b := openDashboard(t, &dashboard{db: db})
	b.login("open sesame")
	var v activityView
	b.ask("GET", "/api/activity", &v)
	want := liveView{Path: "/users", Where: [][3]any{{"city", "==", "Paris"}}, Sort: "age", Desc: true, Limit: 5, Watches: 1, Updates: 1}
	if len(v.Queries) != 1 || !reflect.DeepEqual(v.Queries[0], want) {
		t.Errorf("queries are %+v", v.Queries)
	}
	if len(v.Users) != 1 || v.Users[0].Clients != 1 || v.Users[0].Watches != 1 {
		t.Errorf("users are %+v", v.Users)
	}
	if last := v.Recent[len(v.Recent)-1]; last.Do != "update" || last.Path != "/users/leo" {
		t.Errorf("the last request is %+v", last)
	}
	var samples []sample
	b.ask("GET", "/api/samples", &samples)
	if len(samples) != 2 || samples[0].Saves.Count != 2 || samples[0].Sent != 1 || samples[0].Reads.Count != 1 || samples[1].Saves.Count != 0 {
		t.Errorf("samples are %+v", samples)
	}
	b.ask("GET", "/api/samples?after=1000", &samples)
	if len(samples) != 1 || samples[0].At != 2000 {
		t.Errorf("later samples are %+v", samples)
	}
}

func TestMeter(t *testing.T) {
	var m meter
	for range 98 {
		m.add(time.Millisecond)
	}
	m.add(100 * time.Millisecond)
	m.add(time.Hour)
	got := m.take()
	if got.Count != 100 || got.Typical < 0.8 || got.Typical > 1.2 || got.Slow < 80 || got.Slow > 120 {
		t.Errorf("got %+v", got)
	}
	if got := m.take(); got != (timing{}) {
		t.Errorf("got %+v from an empty meter", got)
	}
}

func TestDashboardFolders(t *testing.T) {
	db := openTest(t, t.TempDir(), Schema{"/a/*/b": {}, "/a/*/c": {}, "/d": {}})
	defer db.shut(t)
	for i := range 5 {
		for _, name := range []string{"1", "2"} {
			db.must(t, "set", fmt.Sprintf("/a/%d/b/%s", i, name), map[string]any{"x": 1})
		}
		db.must(t, "set", fmt.Sprintf("/a/%d/c/1", i), map[string]any{"x": 1})
	}
	f := mustPlace(t, db, "/a/1/b").folder
	first, err := db.dirs(f, "", 3)
	if err != nil {
		t.Fatal(err)
	}
	rest, err := db.dirs(f, first[len(first)-1], 3)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(append(first, rest...), " "); got != "/a/0/b /a/1/b /a/2/b /a/3/b /a/4/b" {
		t.Errorf("got %s", got)
	}
}

func TestDashboardBackup(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)
	dir, backupNow := t.TempDir(), make(chan chan error)
	go func() {
		finished := <-backupNow
		finished <- db.backup(dir, 24, time.Now())
	}()
	b := openDashboard(t, &dashboard{db: db, backups: dir, keep: 24, backupNow: backupNow})
	b.login("open sesame")
	if got := b.ask("POST", "/api/backup", nil); got != 200 {
		t.Fatalf("a backup gives %d", got)
	}
	var v serverView
	b.ask("GET", "/api/server", &v)
	if len(v.Backups) != 1 || len(v.Folders) != len(testSchema) || !v.Folders[0].Indexes[0].Ready {
		t.Errorf("got %+v", v)
	}
}
