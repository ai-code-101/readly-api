package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/ai-code-101/readly-api/internal/blob"
	"github.com/ai-code-101/readly-api/internal/epub"
	"github.com/ai-code-101/readly-api/internal/httpapi"
	"github.com/ai-code-101/readly-api/internal/store"
)

// fakeGoogle accepts tokens of the form "google:<sub>:<email>:<name>".
func fakeGoogle(_ context.Context, tok string) (*store.GoogleIdentity, error) {
	p := strings.Split(tok, ":")
	if len(p) != 4 || p[0] != "google" {
		return nil, errors.New("bad token")
	}
	return &store.GoogleIdentity{Subject: p[1], Email: p[2], Name: p[3]}, nil
}

func newCommunityServer(t *testing.T) (srvURL string, call func(c *http.Client, method, path, body string) (int, string)) {
	t.Helper()
	dir := t.TempDir()
	local, err := blob.NewLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	srv, _ := newServerStore(t, httpapi.Options{VerifyGoogle: fakeGoogle, Blob: local})
	return srv.URL, func(c *http.Client, method, path, body string) (int, string) {
		t.Helper()
		return callURL(t, c, srv.URL, method, path, body)
	}
}

func callURL(t *testing.T, c *http.Client, base, method, path, body string) (int, string) {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, base+path, r)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if strings.HasPrefix(path, "/api/v1/admin") {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func field(t *testing.T, body, key string) string {
	t.Helper()
	m := regexp.MustCompile(`"` + key + `":"([^"]*)"`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no %q in %s", key, body)
	}
	return m[1]
}

func signIn(t *testing.T, call func(*http.Client, string, string, string) (int, string), sub, name string) *http.Client {
	t.Helper()
	c := client(t)
	code, body := call(c, "POST", "/api/v1/auth/google", `{"credential":"google:`+sub+`:`+sub+`@example.com:`+name+`"}`)
	if code != 200 || !strings.Contains(body, `"hasProfile":false`) || !strings.Contains(body, `"displayName":"`+name+`"`) {
		t.Fatalf("google sign-in: %d %s", code, body)
	}
	return c
}

func TestProfilesAndCommunity(t *testing.T) {
	base, call := newCommunityServer(t)
	anon := client(t)

	// Bad Google tokens are refused.
	if code, _ := call(anon, "POST", "/api/v1/auth/google", `{"credential":"nope"}`); code != 401 {
		t.Fatalf("bad token: %d", code)
	}
	ama := signIn(t, call, "sub-ama", "Ama Mensah")
	kofi := signIn(t, call, "sub-kofi", "Kofi")

	// Signing in again with the same Google account is the same user.
	again := signIn(t, call, "sub-ama", "Ama Mensah")
	_, a1 := call(ama, "GET", "/api/v1/me", "")
	_, a2 := call(again, "GET", "/api/v1/me", "")
	if field(t, a1, "id") != field(t, a2, "id") {
		t.Fatal("same Google account created two users")
	}

	// Community needs a profile.
	if code, body := call(ama, "POST", "/api/v1/community/posts", `{"body":"hi"}`); code != 403 || !strings.Contains(body, `"code":"profile_required"`) {
		t.Fatalf("post without profile: %d %s", code, body)
	}
	if code, body := call(anon, "POST", "/api/v1/community/posts", `{"body":"hi"}`); code != 401 || !strings.Contains(body, `"code":"signin_required"`) {
		t.Fatalf("post signed out: %d %s", code, body)
	}

	// Usernames: rules, reserved names, uniqueness regardless of case.
	for _, bad := range []string{`"ab"`, `"has space"`, `"admin"`, `"émoji"`} {
		if code, _ := call(ama, "PUT", "/api/v1/me/profile", `{"username":`+bad+`}`); code != 400 {
			t.Fatalf("username %s accepted: %d", bad, code)
		}
	}
	if code, body := call(ama, "PUT", "/api/v1/me/profile", `{"username":"Ama_Reads","bio":"I love novels"}`); code != 200 ||
		!strings.Contains(body, `"username":"ama_reads"`) || !strings.Contains(body, `"hasProfile":true`) {
		t.Fatalf("set profile: %d %s", code, body)
	}
	if _, body := call(kofi, "GET", "/api/v1/usernames/AMA_READS", ""); !strings.Contains(body, `"available":false`) {
		t.Fatalf("taken username shown available: %s", body)
	}
	if _, body := call(ama, "GET", "/api/v1/usernames/ama_reads", ""); !strings.Contains(body, `"available":true`) {
		t.Fatalf("own username should be available to its owner: %s", body)
	}
	if code, _ := call(kofi, "PUT", "/api/v1/me/profile", `{"username":"AMA_reads"}`); code != 409 {
		t.Fatalf("duplicate username: %d", code)
	}
	if code, _ := call(kofi, "PUT", "/api/v1/me/profile", `{"username":"kofi","displayName":"  Kofi   Boateng "}`); code != 200 {
		t.Fatalf("kofi profile: %d", code)
	}
	if _, body := call(anon, "GET", "/api/v1/users/KOFI", ""); !strings.Contains(body, `"displayName":"Kofi Boateng"`) ||
		strings.Contains(body, "example.com") {
		t.Fatalf("public profile: %s", body)
	}

	// Profile picture: uploaded, cropped, served; replacing it changes the URL.
	img := image.NewRGBA(image.Rect(0, 0, 400, 300))
	for x := 0; x < 400; x++ {
		img.Set(x, 150, color.RGBA{200, 0, 0, 255})
	}
	var pngBuf bytes.Buffer
	_ = png.Encode(&pngBuf, img)
	mb, ct := multipartBody(t, nil, map[string][]byte{"image": pngBuf.Bytes()})
	req, _ := http.NewRequest("PUT", base+"/api/v1/me/avatar", mb)
	req.Header.Set("Content-Type", ct)
	res, err := ama.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	ab, _ := io.ReadAll(res.Body)
	res.Body.Close()
	avatar := field(t, string(ab), "avatarUrl")
	if res.StatusCode != 200 || avatar == "" {
		t.Fatalf("avatar upload: %d %s", res.StatusCode, ab)
	}
	ares, err := http.Get(base + avatar)
	if err != nil {
		t.Fatal(err)
	}
	pic, _ := io.ReadAll(ares.Body)
	ares.Body.Close()
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(pic)); err != nil || cfg.Width != 256 || cfg.Height != 256 {
		t.Fatalf("avatar not a 256px square: %v %+v", err, cfg)
	}
	if code, body := call(ama, "DELETE", "/api/v1/me/avatar", ""); code != 200 || !strings.Contains(body, `"avatarUrl":""`) {
		t.Fatalf("remove avatar: %d %s", code, body)
	}

	// A published book to discuss.
	sample := epub.BuildSample("Things Fall Apart", "Chinua Achebe")
	mbk, ctk := multipartBody(t, map[string]string{"metadata": `{"status":"published"}`}, map[string][]byte{"epub": sample})
	breq, _ := http.NewRequest("POST", base+"/api/v1/admin/books", mbk)
	breq.Header.Set("Content-Type", ctk)
	breq.Header.Set("Authorization", "Bearer "+token)
	if bres, err := http.DefaultClient.Do(breq); err != nil || bres.StatusCode != 201 {
		t.Fatalf("create book: %v %v", err, bres)
	}

	// Posts: general and about a book.
	code, body := call(ama, "POST", "/api/v1/community/posts", `{"body":"  What should I read next?  "}`)
	if code != 201 || !strings.Contains(body, `"body":"What should I read next?"`) || !strings.Contains(body, `"mine":true`) {
		t.Fatalf("create post: %d %s", code, body)
	}
	general := field(t, body, "id")
	code, body = call(kofi, "POST", "/api/v1/community/posts", `{"body":"Okonkwo's ending!","spoiler":true,"bookSlug":"things-fall-apart"}`)
	if code != 201 || !strings.Contains(body, `"slug":"things-fall-apart"`) || !strings.Contains(body, `"spoiler":true`) {
		t.Fatalf("book post: %d %s", code, body)
	}
	bookPost := field(t, body, "id")
	if code, _ := call(kofi, "POST", "/api/v1/community/posts", `{"body":"x","bookSlug":"no-such-book"}`); code != 400 {
		t.Fatalf("post about missing book: %d", code)
	}
	if code, _ := call(kofi, "POST", "/api/v1/community/posts", `{"body":"   "}`); code != 400 {
		t.Fatalf("empty post: %d", code)
	}

	// Feed and per-book discussion are public; private details never leak.
	_, feed := call(anon, "GET", "/api/v1/community/posts", "")
	if !strings.Contains(feed, `"total":2`) || strings.Contains(feed, "example.com") || strings.Contains(feed, "sub-") {
		t.Fatalf("feed: %s", feed)
	}
	if _, body := call(anon, "GET", "/api/v1/community/posts?book=things-fall-apart", ""); !strings.Contains(body, `"total":1`) {
		t.Fatalf("book discussion: %s", body)
	}
	if _, body := call(anon, "GET", "/api/v1/community/posts?user=AMA_READS", ""); !strings.Contains(body, `"total":1`) {
		t.Fatalf("user posts: %s", body)
	}

	// Only the author can edit or delete.
	if code, _ := call(kofi, "PUT", "/api/v1/community/posts/"+general, `{"body":"hijack"}`); code != 404 {
		t.Fatalf("edit someone else's post: %d", code)
	}
	if code, body := call(ama, "PUT", "/api/v1/community/posts/"+general, `{"body":"What should I read next? (fiction)"}`); code != 200 || !strings.Contains(body, `"editedAt":"`) {
		t.Fatalf("edit own post: %d %s", code, body)
	}

	// Comments and likes.
	code, body = call(kofi, "POST", "/api/v1/community/posts/"+general+"/comments", `{"body":"Americanah!"}`)
	if code != 201 {
		t.Fatalf("comment: %d %s", code, body)
	}
	comment := field(t, body, "id")
	for i := 0; i < 2; i++ { // liking twice counts once
		if code, body := call(ama, "PUT", "/api/v1/community/posts/"+general+"/like", ""); code != 200 || !strings.Contains(body, `"likeCount":1`) {
			t.Fatalf("like: %d %s", code, body)
		}
	}
	if code, body := call(ama, "PUT", "/api/v1/community/comments/"+comment+"/like", ""); code != 200 || !strings.Contains(body, `"likeCount":1`) {
		t.Fatalf("like comment: %d %s", code, body)
	}
	_, body = call(ama, "GET", "/api/v1/community/posts/"+general, "")
	var detail struct {
		Post struct {
			LikedByMe    bool `json:"likedByMe"`
			CommentCount int  `json:"commentCount"`
		} `json:"post"`
		Comments []struct {
			Body   string `json:"body"`
			Author struct {
				Username string `json:"username"`
			} `json:"author"`
		} `json:"comments"`
	}
	if err := json.Unmarshal([]byte(body), &detail); err != nil || !detail.Post.LikedByMe || detail.Post.CommentCount != 1 ||
		len(detail.Comments) != 1 || detail.Comments[0].Author.Username != "kofi" {
		t.Fatalf("post detail: %v %s", err, body)
	}
	if code, _ := call(ama, "DELETE", "/api/v1/community/comments/"+comment, ""); code != 404 {
		t.Fatalf("delete someone else's comment: %d", code)
	}

	// Reports -> moderation queue -> hide.
	if code, _ := call(ama, "POST", "/api/v1/community/reports", `{"targetType":"post","targetId":"`+bookPost+`","reason":"spoiler"}`); code != 204 {
		t.Fatalf("report: %d", code)
	}
	if _, body := call(anon, "GET", "/api/v1/admin/community/reports", ""); !strings.Contains(body, `"targetId":"`+bookPost+`"`) ||
		!strings.Contains(body, `"reasons":["spoiler"]`) {
		t.Fatalf("reports queue: %s", body)
	}
	if code, _ := call(anon, "POST", "/api/v1/admin/community/reports/resolve", `{"targetType":"post","targetId":"`+bookPost+`","action":"hide"}`); code != 204 {
		t.Fatalf("resolve: %d", code)
	}
	if code, _ := call(anon, "GET", "/api/v1/community/posts/"+bookPost, ""); code != 404 {
		t.Fatalf("hidden post still public: %d", code)
	}
	if _, body := call(anon, "GET", "/api/v1/admin/community/reports", ""); body != "[]\n" {
		t.Fatalf("queue not cleared: %s", body)
	}

	// Suspension blocks posting.
	_, me := call(kofi, "GET", "/api/v1/me", "")
	kofiID := field(t, me, "id")
	if code, _ := call(anon, "PUT", "/api/v1/admin/users/"+kofiID+"/suspension", `{"suspended":true}`); code != 200 {
		t.Fatalf("suspend: %d", code)
	}
	if code, body := call(kofi, "POST", "/api/v1/community/posts", `{"body":"hello"}`); code != 403 || !strings.Contains(body, `"code":"suspended"`) {
		t.Fatalf("suspended user posted: %d %s", code, body)
	}
	if _, body := call(anon, "GET", "/api/v1/admin/users?q=kofi", ""); !strings.Contains(body, `"total":1`) || !strings.Contains(body, `"suspendedAt":"`) {
		t.Fatalf("admin users: %s", body)
	}

	// Deleting your own post removes it from the feed.
	if code, _ := call(ama, "DELETE", "/api/v1/community/posts/"+general, ""); code != 204 {
		t.Fatalf("delete own post: %d", code)
	}
	if _, body := call(anon, "GET", "/api/v1/community/posts", ""); !strings.Contains(body, `"total":0`) {
		t.Fatalf("feed after delete/hide: %s", body)
	}
}

func TestAudiobookUpload(t *testing.T) {
	base, call := newCommunityServer(t)
	c := client(t)
	sample := epub.BuildSample("Heard Book", "A. Voice")
	mb, ct := multipartBody(t, map[string]string{"metadata": `{"status":"published"}`}, map[string][]byte{"epub": sample})
	req, _ := http.NewRequest("POST", base+"/api/v1/admin/books", mb)
	req.Header.Set("Content-Type", ct)
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil || res.StatusCode != 201 {
		t.Fatalf("create book: %v %v", err, res)
	}
	bb, _ := io.ReadAll(res.Body)
	res.Body.Close()
	bookID := field(t, string(bb), "id")

	if code, _ := call(c, "POST", "/api/v1/admin/books/"+bookID+"/audio", `{"title":"Ch 1","contentType":"text/plain"}`); code != 400 {
		t.Fatalf("non-audio accepted: %d", code)
	}
	upload := func(title, data string) string {
		code, body := call(c, "POST", "/api/v1/admin/books/"+bookID+"/audio", `{"title":"`+title+`","contentType":"audio/mpeg","durationSeconds":61}`)
		if code != 201 {
			t.Fatalf("create audio: %d %s", code, body)
		}
		id := field(t, body, "id")
		// Not uploaded yet -> can't be completed.
		if code, _ := call(c, "POST", "/api/v1/admin/audio/"+id+"/complete", ""); code != 409 {
			t.Fatalf("complete before upload: %d", code)
		}
		upURL := regexp.MustCompile(`"upload":\{"url":"([^"]+)"`).FindStringSubmatch(body)[1]
		put, _ := http.NewRequest("PUT", upURL, strings.NewReader(data))
		put.Header.Set("Content-Type", "audio/mpeg")
		pres, err := http.DefaultClient.Do(put)
		if err != nil || pres.StatusCode != 200 {
			t.Fatalf("upload: %v %v", err, pres)
		}
		if code, body := call(c, "POST", "/api/v1/admin/audio/"+id+"/complete", ""); code != 200 || !strings.Contains(body, `"status":"ready"`) {
			t.Fatalf("complete: %d %s", code, body)
		}
		return id
	}
	// A tampered upload URL is rejected.
	if code, _ := callURL(t, c, base, "PUT", "/api/v1/uploads/abc.def", "x"); code != 403 {
		t.Fatalf("forged upload: %d", code)
	}
	ch1 := upload("Chapter 1", "ID3-chapter-one-audio")
	ch2 := upload("Chapter 2", "ID3-chapter-two")

	// Public listing and streaming with Range.
	_, body := call(c, "GET", "/api/v1/books/heard-book", "")
	if !strings.Contains(body, `"audioTracks":2`) || !strings.Contains(body, `"audioSeconds":122`) {
		t.Fatalf("book audio summary: %s", body)
	}
	if _, body := call(c, "GET", "/api/v1/books?audio=1", ""); !strings.Contains(body, `"total":1`) {
		t.Fatalf("audio filter: %s", body)
	}
	_, body = call(c, "GET", "/api/v1/books/heard-book/audio", "")
	var tracks []struct {
		ID, Title, URL string
	}
	if err := json.Unmarshal([]byte(body), &tracks); err != nil || len(tracks) != 2 || tracks[0].Title != "Chapter 1" {
		t.Fatalf("tracks: %v %s", err, body)
	}
	rreq, _ := http.NewRequest("GET", base+tracks[0].URL, nil)
	rreq.Header.Set("Range", "bytes=4-10")
	rres, err := http.DefaultClient.Do(rreq)
	if err != nil {
		t.Fatal(err)
	}
	part, _ := io.ReadAll(rres.Body)
	rres.Body.Close()
	if rres.StatusCode != 206 || string(part) != "chapter" {
		t.Fatalf("range: %d %q", rres.StatusCode, part)
	}

	// Reorder, rename, delete.
	if code, body := call(c, "PUT", "/api/v1/admin/books/"+bookID+"/audio/order", `{"ids":["`+ch2+`","`+ch1+`"]}`); code != 200 ||
		strings.Index(body, "Chapter 2") > strings.Index(body, "Chapter 1") {
		t.Fatalf("reorder: %d %s", code, body)
	}
	if code, _ := call(c, "PUT", "/api/v1/admin/books/"+bookID+"/audio/order", `{"ids":["`+ch2+`"]}`); code != 400 {
		t.Fatalf("partial reorder: %d", code)
	}
	if code, body := call(c, "PUT", "/api/v1/admin/audio/"+ch1, `{"title":"Prologue"}`); code != 200 || !strings.Contains(body, `"title":"Prologue"`) {
		t.Fatalf("rename: %d %s", code, body)
	}
	if code, _ := call(c, "DELETE", "/api/v1/admin/audio/"+ch1, ""); code != 204 {
		t.Fatalf("delete: %d", code)
	}
	if code, _ := call(c, "GET", tracks[0].URL, ""); code != 404 {
		t.Fatalf("deleted chapter still served: %d", code)
	}
}

func TestEmailPasswordAccounts(t *testing.T) {
	_, call := newCommunityServer(t)
	c := client(t)

	// Sign-up needs a valid email, a username and an 8+ character password.
	for _, bad := range []string{
		`{"email":"nope","password":"longenough","username":"esi"}`,
		`{"email":"esi@gmail.com","password":"short","username":"esi"}`,
		`{"email":"esi@gmail.com","password":"longenough"}`,
		`{"email":"esi@gmail.com","password":"longenough","username":"readly"}`,
	} {
		if code, _ := call(c, "POST", "/api/v1/auth/signup", bad); code != 400 {
			t.Fatalf("bad sign-up %s accepted: %d", bad, code)
		}
	}
	code, body := call(c, "POST", "/api/v1/auth/signup", `{"email":"Esi.Owusu@Gmail.com","password":"baobab-tree","username":"Esi_Reads","displayName":"Esi Owusu"}`)
	if code != 201 || !strings.Contains(body, `"username":"esi_reads"`) || !strings.Contains(body, `"hasProfile":true`) ||
		!strings.Contains(body, `"email":"esi.owusu@gmail.com"`) || !strings.Contains(body, `"hasPassword":true`) || strings.Contains(body, "baobab") {
		t.Fatalf("sign-up: %d %s", code, body)
	}
	// Signed in straight away: can post.
	if code, _ := call(c, "POST", "/api/v1/community/posts", `{"body":"Hello Readly"}`); code != 201 {
		t.Fatalf("post after sign-up: %d", code)
	}
	// Email and username are unique.
	other := client(t)
	if code, body := call(other, "POST", "/api/v1/auth/signup", `{"email":"ESI.OWUSU@gmail.com","password":"longenough","username":"someone"}`); code != 409 || !strings.Contains(body, "email_taken") {
		t.Fatalf("duplicate email: %d %s", code, body)
	}
	if code, body := call(other, "POST", "/api/v1/auth/signup", `{"email":"kwame@gmail.com","password":"longenough","username":"ESI_READS"}`); code != 409 || !strings.Contains(body, "username_taken") {
		t.Fatalf("duplicate username: %d %s", code, body)
	}

	// Sign in.
	fresh := client(t)
	if code, body := call(fresh, "POST", "/api/v1/auth/signin", `{"email":"esi.owusu@gmail.com","password":"wrong-password"}`); code != 401 || !strings.Contains(body, "bad_credentials") {
		t.Fatalf("wrong password: %d %s", code, body)
	}
	if code, _ := call(fresh, "POST", "/api/v1/auth/signin", `{"email":"nobody@gmail.com","password":"whatever1"}`); code != 401 {
		t.Fatalf("unknown email: %d", code)
	}
	if code, body := call(fresh, "POST", "/api/v1/auth/signin", `{"email":" ESI.owusu@gmail.com ","password":"baobab-tree"}`); code != 200 || !strings.Contains(body, `"username":"esi_reads"`) {
		t.Fatalf("sign in: %d %s", code, body)
	}

	// Change password.
	if code, _ := call(fresh, "PUT", "/api/v1/me/password", `{"current":"nope","new":"new-password-1"}`); code != 400 {
		t.Fatalf("change with wrong current: %d", code)
	}
	if code, _ := call(fresh, "PUT", "/api/v1/me/password", `{"current":"baobab-tree","new":"new-password-1"}`); code != 204 {
		t.Fatalf("change password: %d", code)
	}
	if code, _ := call(client(t), "POST", "/api/v1/auth/signin", `{"email":"esi.owusu@gmail.com","password":"new-password-1"}`); code != 200 {
		t.Fatalf("sign in with new password: %d", code)
	}

	// Google with the same verified email is the same account, not a new one.
	g := client(t)
	code, body = call(g, "POST", "/api/v1/auth/google", `{"credential":"google:esi-google:esi.owusu@gmail.com:Esi"}`)
	if code != 200 || !strings.Contains(body, `"username":"esi_reads"`) || !strings.Contains(body, `"googleLinked":true`) {
		t.Fatalf("google links to email account: %d %s", code, body)
	}

	// A Google-only account gets a helpful message on the password form.
	signIn(t, call, "kofi-google", "Kofi")
	if code, body := call(client(t), "POST", "/api/v1/auth/signin", `{"email":"kofi-google@example.com","password":"whatever1"}`); code != 401 || !strings.Contains(body, "use_google") {
		t.Fatalf("google-only account: %d %s", code, body)
	}

	// Repeated failures are slowed down.
	b := client(t)
	for i := 0; i < 10; i++ {
		call(b, "POST", "/api/v1/auth/signin", `{"email":"esi.owusu@gmail.com","password":"guess"}`)
	}
	if code, _ := call(b, "POST", "/api/v1/auth/signin", `{"email":"esi.owusu@gmail.com","password":"new-password-1"}`); code != 429 {
		t.Fatalf("brute force not limited: %d", code)
	}
}

func TestNotificationsAndPopular(t *testing.T) {
	_, call := newCommunityServer(t)
	mk := func(sub, user string) *http.Client {
		c := signIn(t, call, sub, user)
		if code, _ := call(c, "PUT", "/api/v1/me/profile", `{"username":"`+user+`"}`); code != 200 {
			t.Fatalf("profile %s: %d", user, code)
		}
		return c
	}
	ama, kofi, esi := mk("s-ama", "ama"), mk("s-kofi", "kofi"), mk("s-esi", "esi")

	_, body := call(ama, "POST", "/api/v1/community/posts", `{"body":"Reading with @Kofi and @nobody_here tonight"}`)
	post := field(t, body, "id")
	_, body = call(ama, "POST", "/api/v1/community/posts", `{"body":"A quiet post"}`)
	quiet := field(t, body, "id")

	// Mention -> kofi.
	if _, body := call(kofi, "GET", "/api/v1/me/notifications", ""); !strings.Contains(body, `"kind":"mention"`) || !strings.Contains(body, `"unread":1`) {
		t.Fatalf("mention: %s", body)
	}
	// Comment -> ama (author); a later comment -> kofi as a reply.
	call(kofi, "POST", "/api/v1/community/posts/"+post+"/comments", `{"body":"Count me in"}`)
	call(esi, "POST", "/api/v1/community/posts/"+post+"/comments", `{"body":"Me too"}`)
	// Likes notify once, never for your own posts.
	call(kofi, "PUT", "/api/v1/community/posts/"+post+"/like", "")
	call(kofi, "DELETE", "/api/v1/community/posts/"+post+"/like", "")
	call(kofi, "PUT", "/api/v1/community/posts/"+post+"/like", "")
	call(ama, "PUT", "/api/v1/community/posts/"+post+"/like", "")

	_, body = call(ama, "GET", "/api/v1/me/notifications", "")
	var got struct {
		Items []struct {
			Kind  string `json:"kind"`
			Actor struct {
				Username string `json:"username"`
			} `json:"actor"`
		} `json:"items"`
		Unread int `json:"unread"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	kinds := []string{}
	for _, n := range got.Items {
		kinds = append(kinds, n.Kind+":"+n.Actor.Username)
	}
	want := "like_post:kofi comment:esi comment:kofi"
	if strings.Join(kinds, " ") != want || got.Unread != 3 {
		t.Fatalf("ama's notifications = %v (unread %d), want %s", kinds, got.Unread, want)
	}
	if _, body := call(kofi, "GET", "/api/v1/me/notifications", ""); !strings.Contains(body, `"kind":"reply"`) {
		t.Fatalf("reply notification: %s", body)
	}
	// Mark read.
	if code, _ := call(ama, "POST", "/api/v1/me/notifications/read", ""); code != 204 {
		t.Fatalf("mark read: %d", code)
	}
	if _, body := call(ama, "GET", "/api/v1/me/notifications/unread", ""); body != "{\"unread\":0}\n" {
		t.Fatalf("unread after read: %s", body)
	}

	// Popular puts the liked, discussed post first; latest puts the newest first.
	if _, body := call(esi, "GET", "/api/v1/community/posts?sort=popular", ""); strings.Index(body, post) > strings.Index(body, quiet) {
		t.Fatalf("popular order: %s", body)
	}
	if _, body := call(esi, "GET", "/api/v1/community/posts", ""); strings.Index(body, quiet) > strings.Index(body, post) {
		t.Fatalf("latest order: %s", body)
	}
	// Profile stats.
	if _, body := call(esi, "GET", "/api/v1/users/ama", ""); !strings.Contains(body, `"posts":2`) || !strings.Contains(body, `"likesReceived":2`) {
		t.Fatalf("stats: %s", body)
	}
}
