package ctrlsubsonic

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/stretchr/testify/require"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/handlerutil"
)

type socketFixture struct {
	*fixture
	t      *testing.T
	notify chan struct{}
	url    string
}

func newSocketFixture(t *testing.T) *socketFixture {
	t.Helper()
	f := &socketFixture{fixture: newFixture(t), t: t, notify: make(chan struct{}, 1)}
	contr, err := New(f.dbc, db.NewUserCache(f.dbc, time.Minute), nil, false,
		nil, "", "", nil, nil, nil, nil, nil, nil, nil, nil, nil, f.contr.library, nil,
		nil, func(in string) string { return in })
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = f.contr.library.Run(ctx, f.notify, func() bool { return false })
	}()
	server := httptest.NewServer(handlerutil.Log(contr))
	t.Cleanup(func() {
		server.CloseClientConnections()
		server.Close()
		cancel()
		<-stopped
	})
	f.url = server.URL
	return f
}

func (f *socketFixture) dial(user *db.User) (*websocket.Conn, error) {
	q := url.Values{"u": {user.Name}, "p": {user.Password}, "c": {mockClientName}}
	conn, _, err := websocket.Dial(f.t.Context(), f.url+"/librarySocket?"+q.Encode(), &websocket.DialOptions{ //nolint:bodyclose
		HTTPHeader:      map[string][]string{"Origin": {"file://"}},
		CompressionMode: websocket.CompressionNoContextTakeover,
	})
	if err == nil {
		conn.SetReadLimit(-1)
		f.t.Cleanup(func() { _ = conn.CloseNow() })
	}
	return conn, err
}

func (f *socketFixture) connect(user *db.User) *websocket.Conn {
	f.t.Helper()
	conn, err := f.dial(user)
	require.NoError(f.t, err)
	return conn
}

func (f *socketFixture) send(conn *websocket.Conn, message string) {
	f.t.Helper()
	require.NoError(f.t, conn.Write(f.t.Context(), websocket.MessageText, []byte(message)))
}

type received struct {
	Type, ID, Revision, Code, Message string
	Retry, More                       bool
	Tables                            map[string]map[string][]any
	Removed                           map[string][]string
}

func (f *socketFixture) receive(conn *websocket.Conn) (msg received) {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.t.Context(), 10*time.Second)
	defer cancel()
	require.NoError(f.t, wsjson.Read(ctx, conn, &msg))
	return msg
}

func (f *socketFixture) revision(user *db.User) string {
	f.t.Helper()
	require.NoError(f.t, f.contr.library.Sync(f.t.Context()))
	rr, req := makeHTTPMock(url.Values{}, user)
	respRaw(f.contr.ServeGetLibrary).ServeHTTP(rr, req)
	var file received
	require.NoError(f.t, json.NewDecoder(rr.Body).Decode(&file))
	return file.Revision
}

func (f *socketFixture) subscribe(conn *websocket.Conn, since string) received {
	f.t.Helper()
	f.send(conn, fmt.Sprintf(`{"type":"subscribe","since":%q}`, since))
	return f.receive(conn)
}

func TestLibrarySocket(t *testing.T) {
	t.Parallel()
	f := newSocketFixture(t)
	adminRevision, altRevision := f.revision(f.admin), f.revision(f.alt)

	one, two, other := f.connect(f.admin), f.connect(f.admin), f.connect(f.alt)
	for conn, revision := range map[*websocket.Conn]string{one: adminRevision, two: adminRevision, other: altRevision} {
		msg := f.subscribe(conn, revision)
		require.Equal(t, received{Type: "changes", Revision: revision, Tables: map[string]map[string][]any{}, Removed: map[string][]string{}}, msg)
	}

	// an action is confirmed, and gets to every connection of the user
	id := f.albumCa.SID().String()
	star := fmt.Sprintf(`{"type":"star","id":"1","item":%q,"time":1600000000123}`, id)
	f.send(one, star)
	first, second := f.receive(one), f.receive(one)
	if first.Type != "done" {
		first, second = second, first
	}
	require.Equal(t, received{Type: "done", ID: "1"}, first)
	pushed := f.receive(two)
	require.Equal(t, pushed, second)
	require.Equal(t, map[string][]any{"id": {id}, "starred": {1600000000123.0}, "rating": {0.0}}, pushed.Tables["userAlbums"])

	// a repeated one is only confirmed. what comes next are changes from elsewhere, for everybody
	f.send(one, star)
	require.Equal(t, received{Type: "done", ID: "1"}, f.receive(one))
	require.NoError(t, f.dbc.Exec(`DELETE FROM albums WHERE id=?`, strings.TrimPrefix(id, "al-")).Error)
	f.notify <- struct{}{}
	for _, conn := range []*websocket.Conn{one, two, other} {
		removed := map[string][]string{}
		for len(removed["albums"]) == 0 {
			for table, ids := range f.receive(conn).Removed {
				removed[table] = append(removed[table], ids...)
			}
		}
		require.Equal(t, []string{id}, removed["albums"])
		require.Equal(t, conn != other, len(removed["userAlbums"]) > 0)
	}

	// someone who comes back gets what they missed
	late := f.connect(f.admin)
	require.Equal(t, []string{id}, f.subscribe(late, adminRevision).Removed["albums"])
}

// the last page of changes says so, even if there is nothing on it
func TestLibrarySocketPages(t *testing.T) {
	t.Parallel()
	f := newSocketFixture(t)
	before := f.revision(f.admin)

	// with their album, that is exactly one page
	require.NoError(t, f.dbc.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<999)
		INSERT INTO tracks (album_id, filename, created_at) SELECT ?, 'new-' || i, '2020-01-01' FROM n`, f.albumCa.ID).Error)
	require.NoError(t, f.contr.library.Sync(t.Context()))

	conn := f.connect(f.admin)
	page := f.subscribe(conn, before)
	require.True(t, page.More)
	require.Len(t, page.Tables["songs"]["id"], 999)
	require.Len(t, page.Tables["albums"]["id"], 1)
	last := f.receive(conn)
	require.False(t, last.More)
	require.Empty(t, last.Tables)
}

func TestLibrarySocketReset(t *testing.T) {
	t.Parallel()
	f := newSocketFixture(t)
	conn := f.connect(f.admin)
	require.Equal(t, received{Type: "reset"}, f.subscribe(conn, "unknown"))
	revision := f.revision(f.admin)
	msg := f.subscribe(conn, revision)
	require.Equal(t, "changes", msg.Type)
	require.Equal(t, revision, msg.Revision)
}

func TestLibrarySocketFailed(t *testing.T) {
	t.Parallel()
	f := newSocketFixture(t)
	conn := f.connect(f.admin)
	for _, tt := range []struct{ message, id, code string }{
		{`not json`, "", "invalid"},
		{`{"type":"somethingNew","id":"1"}`, "1", "invalid"},
		{`{"type":"star","item":"al-1"}`, "", "invalid"},
		{`{"type":"star","id":"2","item":"al"}`, "2", "invalid"},
		{`{"type":"rate","id":"3","item":"al-1"}`, "3", "invalid"},
		{`{"type":"play","id":"4","item":"tr-1"}`, "4", "invalid"},
		{`{"type":"star","id":"5","item":"al-9999"}`, "5", "notFound"},
	} {
		f.send(conn, tt.message)
		msg := f.receive(conn)
		require.NotEmpty(t, msg.Message)
		msg.Message = ""
		require.Equal(t, received{Type: "failed", ID: tt.id, Code: tt.code}, msg, tt.message)
	}
}

func TestLibrarySocketUser(t *testing.T) {
	t.Parallel()
	f := newSocketFixture(t)
	_, err := f.dial(&db.User{Name: f.admin.Name, Password: "wrong"})
	require.Error(t, err)

	connect := func(aliveInterval time.Duration) *websocket.Conn {
		t.Helper()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			s := &librarySocket{conn: conn, library: f.contr.library, userCache: db.NewUserCache(f.dbc, 0), subscribe: make(chan string)}
			s.user.Store(f.admin)
			_ = s.run(r.Context(), aliveInterval)
		}))
		t.Cleanup(server.Close)
		conn, _, err := websocket.Dial(t.Context(), server.URL, nil) //nolint:bodyclose
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.CloseNow() })
		return conn
	}
	requireClosed := func(conn *websocket.Conn) {
		t.Helper()
		var err error
		for err == nil {
			_, _, err = conn.Read(t.Context())
		}
		require.Equal(t, websocket.StatusPolicyViolation, websocket.CloseStatus(err))
	}
	star := fmt.Sprintf(`{"type":"star","id":"1","item":%q}`, f.albumCa.SID())

	// the server checks now and then if the user is still welcome, and before doing anything for them
	quiet, active := connect(10*time.Millisecond), connect(time.Hour)
	require.Equal(t, received{Type: "alive"}, f.receive(quiet))
	require.Equal(t, received{Type: "alive"}, f.receive(quiet))
	f.send(active, star)
	require.Equal(t, received{Type: "done", ID: "1"}, f.receive(active))

	require.NoError(t, f.dbc.Model(&db.User{ID: f.admin.ID}).Update("password", "changed").Error)
	requireClosed(quiet)
	f.send(active, star)
	requireClosed(active)
}
