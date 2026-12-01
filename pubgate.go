// pubgate: OpenBao の公開側(0.0.0.0:8200)の、入口。
//
// 既定(閉じている): GET/HEAD /healthz だけに、200 を返す(Render Free を眠らせないための、外からの確認用)。
//   それ以外は、OpenBao に、まったく届けずに、404 を返す。OpenBao の本体の API は、NetBird 経由(8210)だけ。
// OPENBAO_PUBLIC=open(緊急の、一時的な再開): すべてを、OpenBao 本体(127.0.0.1:8205)に流す。以前の公開側と同じ。
//   使い終わったら、OPENBAO_PUBLIC を消して、再デプロイする(OpenBao は、再デプロイで封印される。手動で unseal)。
//
// SECRETS_ENC(任意): age のパスフレーズ暗号(scrypt)で暗号化した、シークレットの JSON({"KEY":"値",...})。
//   Render の管理画面には、暗号文だけが載る。設定してあると、起動のたびに「ロック中」になり、
//   POST /unlock(パスワード)で復号するまで、entrypoint.sh は OpenBao も NetBird も起動しない(/healthz は、ロック中も 200)。
//   復号した値は、$SECRETS_DIR(既定 /dev/shm)の、0600 のファイルに 1 回だけ書き出す。entrypoint.sh が読み込んで消す。
//   成功したあとは、/unlock は、404 になる。失敗すると、待ち時間が、倍々に増える(上限 300 秒)。
//   SECRETS_ENC は、age の出力を、そのまま(-a の ASCII)か、base64 の 1 行(age -p x | base64 -w0)で入れる。
//
// 標準ライブラリと、filippo.io/age。
package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"filippo.io/age"
	"filippo.io/age/armor"
)

const (
	secretsFile    = "openbao-secrets.env" // 復号した値(entrypoint.sh が読み込んで、消す)
	unlockedMarker = "openbao-unlocked"    // 復号が済んだ印(entrypoint.sh が作る。コンテナの中だけ)
	maxFormBytes   = 4096
	maxPlainBytes  = 1 << 20
	maxBackoff     = 300 * time.Second
)

var (
	envKeyRe = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	// シェルの動作や、実行ファイルの探索を変えられる名前は、受け付けない
	envDenyRe = regexp.MustCompile(`^(PATH|IFS|ENV|BASH_ENV|SHELL|HOME|PWD|OLDPWD|LD_.*|SECRETS_.*)$`)
)

const unlockPage = `<!doctype html>
<html lang="ja"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="robots" content="noindex"><title>unlock</title>
<style>body{font:16px system-ui,sans-serif;max-width:22rem;margin:20vh auto;padding:0 1rem}
input,button{font:inherit;width:100%;box-sizing:border-box;padding:.5rem;margin-top:.5rem}</style></head>
<body><form method="post" action="/unlock" autocomplete="off">
<label>パスワード<input type="password" name="p" autofocus required autocomplete="off"></label>
<button type="submit">復号して起動</button></form></body></html>
`

type unlocker struct {
	enc string // SECRETS_ENC
	dir string // SECRETS_DIR

	mu    sync.Mutex // 復号は、1 件ずつ(scrypt は、メモリを使う)。失敗の記録も、ここで守る
	fails int
	next  time.Time
}

// ロック中か。SECRETS_ENC があり、まだ復号していない(ファイルも、印も、無い)間だけ、true
func (u *unlocker) active() bool {
	if u.enc == "" {
		return false
	}
	for _, n := range []string{secretsFile, unlockedMarker} {
		if _, err := os.Stat(filepath.Join(u.dir, n)); err == nil {
			return false
		}
	}
	return true
}

func decodeCiphertext(enc string) (io.Reader, error) {
	enc = strings.TrimSpace(enc)
	if strings.HasPrefix(enc, "-----BEGIN AGE ENCRYPTED FILE-----") {
		// 環境変数に貼るとき、改行が、文字の \n になっていても読めるようにする
		enc = strings.ReplaceAll(enc, `\n`, "\n")
		return armor.NewReader(strings.NewReader(enc)), nil
	}
	raw, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(enc), ""))
	if err != nil {
		return nil, errors.New("SECRETS_ENC の形式が不正です(age の ASCII 出力か、base64 の 1 行)")
	}
	return bytes.NewReader(raw), nil
}

type decryptError struct{ msg string }

func (e *decryptError) Error() string { return e.msg }

// 復号して、{"KEY":"値"} を検証する。パスワードの誤りと、設定の誤りは、区別できるように、型を分ける。
func decryptSecrets(enc, pass string) (map[string]string, error) {
	src, err := decodeCiphertext(enc)
	if err != nil {
		return nil, err
	}
	id, err := age.NewScryptIdentity(pass)
	if err != nil {
		return nil, &decryptError{"識別子を作れません"}
	}
	r, err := age.Decrypt(src, id)
	if err != nil {
		return nil, &decryptError{"復号に失敗しました"}
	}
	plain, err := io.ReadAll(io.LimitReader(r, maxPlainBytes+1))
	if err != nil || len(plain) > maxPlainBytes {
		return nil, &decryptError{"復号に失敗しました"}
	}
	var m map[string]string
	if err := json.Unmarshal(plain, &m); err != nil {
		return nil, errors.New("復号できましたが、中身が {\"KEY\":\"値\"} の JSON(値はすべて文字列)ではありません")
	}
	if len(m) == 0 {
		return nil, errors.New("復号できましたが、中身が空です")
	}
	for k, v := range m {
		if !envKeyRe.MatchString(k) || envDenyRe.MatchString(k) {
			return nil, fmt.Errorf("復号できましたが、使えない名前があります: %q", k)
		}
		if strings.ContainsRune(v, 0) {
			return nil, fmt.Errorf("復号できましたが、%s の値に NUL があります", k)
		}
	}
	return m, nil
}

// entrypoint.sh が `.` で読み込めるシェルの形で、0600 で、いったん別名に書いてから、名前を付け替える(途中の状態を、見せない)
func writeEnvFile(dir string, m map[string]string) error {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "export %s='%s'\n", k, strings.ReplaceAll(m[k], "'", `'\''`))
	}
	tmp := filepath.Join(dir, "."+secretsFile+".tmp")
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(b.String()); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, secretsFile))
}

func backoff(fails int) time.Duration {
	if fails > 9 {
		return maxBackoff
	}
	d := time.Duration(1<<uint(fails-1)) * time.Second
	if d > maxBackoff {
		d = maxBackoff
	}
	return d
}

func (u *unlocker) handle(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	h.Set("Content-Type", "text/html; charset=utf-8")
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, unlockPage)
		}
	case http.MethodPost:
		u.submit(w, r)
	default:
		h.Set("Allow", "GET, HEAD, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (u *unlocker) submit(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(10 * time.Second)) // 本文を、だらだら送らせない
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	pass := r.PostForm.Get("p") // URL のクエリには、置かせない(PostForm だけを見る)
	if pass == "" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.active() { // 待っている間に、ほかの要求が、復号を済ませた
		http.NotFound(w, r)
		return
	}
	if wait := time.Until(u.next); wait > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait/time.Second)+1))
		http.Error(w, "too many failed attempts", http.StatusTooManyRequests)
		return
	}

	m, err := decryptSecrets(u.enc, pass)
	debug.FreeOSMemory() // scrypt が使った、メモリ(256MB 前後)を、すぐ返す(このあと OpenBao が、同じコンテナで起動する)
	if err != nil {
		var de *decryptError
		if errors.As(err, &de) { // パスワードの誤り(または、暗号文の破損)
			u.fails++
			u.next = time.Now().Add(backoff(u.fails))
			log.Printf("PUBGATE unlock: 失敗しました(連続 %d 回。次の試行まで %s)", u.fails, backoff(u.fails))
			http.Error(w, "failed", http.StatusForbidden)
			return
		}
		// 設定の誤り(形式、中身)。パスワードは合っているので、待たせない。内容は、ログだけに出す(値は、出さない)
		log.Printf("PUBGATE unlock: %v", err)
		http.Error(w, "invalid secrets payload (see logs)", http.StatusUnprocessableEntity)
		return
	}
	if err := writeEnvFile(u.dir, m); err != nil {
		log.Printf("PUBGATE unlock: %s に書けません: %v", u.dir, err)
		http.Error(w, "internal error (see logs)", http.StatusInternalServerError)
		return
	}
	u.fails = 0
	log.Printf("PUBGATE unlock: 復号しました(%d 件)。起動を続けます", len(m))
	_, _ = io.WriteString(w, "ok\n")
}

func main() {
	listen := os.Getenv("PUBGATE_LISTEN")
	if listen == "" {
		listen = "0.0.0.0:8200"
	}
	upstream := os.Getenv("PUBGATE_UPSTREAM")
	if upstream == "" {
		upstream = "http://127.0.0.1:8205"
	}
	dir := os.Getenv("SECRETS_DIR")
	if dir == "" {
		dir = "/dev/shm"
	}
	unl := &unlocker{enc: os.Getenv("SECRETS_ENC"), dir: dir}

	var handler http.Handler
	if os.Getenv("OPENBAO_PUBLIC") == "open" {
		u, err := url.Parse(upstream)
		if err != nil {
			log.Fatalf("PUBGATE: PUBGATE_UPSTREAM が不正です: %v", err)
		}
		handler = httputil.NewSingleHostReverseProxy(u)
		log.Printf("PUBGATE mode=open: 公開側を、一時的に開いています(緊急用)。終わったら、OPENBAO_PUBLIC を消して再デプロイしてください")
	} else {
		var blocked uint64
		go func() { // 拒否した件数だけを、1 分ごとに、ログに残す(中身は、残さない)
			var last uint64
			for range time.Tick(time.Minute) {
				n := atomic.LoadUint64(&blocked)
				if n != last {
					log.Printf("PUBGATE closed: この 1 分に拒否した要求 %d 件(合計 %d)", n-last, n)
					last = n
				}
			}
		}()
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.URL.Path == "/healthz" {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				w.Header().Set("Cache-Control", "no-store")
				_, _ = w.Write([]byte("ok\n"))
				return
			}
			atomic.AddUint64(&blocked, 1)
			http.NotFound(w, r)
		})
		log.Printf("PUBGATE mode=closed: 公開側は、/healthz だけに応答します")
	}

	if unl.active() {
		log.Printf("PUBGATE unlock: ロック中です。POST /unlock(p=パスワード)で、復号するまで、OpenBao は起動しません")
	}
	root := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/unlock" && unl.active() {
			unl.handle(w, r)
			return
		}
		handler.ServeHTTP(w, r)
	})

	srv := &http.Server{
		Addr:              listen,
		Handler:           root,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	log.Fatal(srv.ListenAndServe())
}
