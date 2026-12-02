// PhoneSync - sync a local Windows folder with Firebase Firestore.
// Standard library only. Builds with Go 1.20 for Windows 7 (32-bit).
package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const chunkSize = 600 * 1024 // bytes per Firestore chunk document

// ---------- Config ----------

type Config struct {
	ProjectID       string `json:"projectId"`
	APIKey          string `json:"apiKey"`
	Email           string `json:"email"`
	Password        string `json:"password"`
	Folder          string `json:"folder"`
	MaxFileMB       int    `json:"maxFileMB"`
	IntervalSeconds int    `json:"intervalSeconds"`
}

func loadConfig(path string) (Config, error) {
	var c Config
	b, err := os.ReadFile(path)
	if err != nil {
		tpl := Config{
			ProjectID:       "YOUR_PROJECT_ID",
			APIKey:          "YOUR_WEB_API_KEY",
			Email:           "you@example.com",
			Password:        "YOUR_PASSWORD",
			Folder:          `C:\PhoneSync`,
			MaxFileMB:       20,
			IntervalSeconds: 10,
		}
		out, _ := json.MarshalIndent(tpl, "", "  ")
		os.WriteFile(path, out, 0644)
		return c, fmt.Errorf("I created config.json next to the program.\nOpen it, fill your Firebase data, and run the program again")
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("config.json is not valid: %v", err)
	}
	if c.ProjectID == "" || strings.HasPrefix(c.ProjectID, "YOUR_") || c.APIKey == "" || strings.HasPrefix(c.APIKey, "YOUR_") || c.Email == "" || c.Password == "" {
		return c, fmt.Errorf("config.json is not complete. Fill projectId, apiKey, email and password")
	}
	if c.Folder == "" {
		c.Folder = `C:\PhoneSync`
	}
	if c.MaxFileMB <= 0 {
		c.MaxFileMB = 20
	}
	if c.IntervalSeconds < 5 {
		c.IntervalSeconds = 5
	}
	return c, nil
}

// ---------- Firestore value types ----------

type fsVal struct {
	S *string `json:"stringValue,omitempty"`
	I *string `json:"integerValue,omitempty"`
	B *bool   `json:"booleanValue,omitempty"`
	Y *string `json:"bytesValue,omitempty"`
}

type fsDoc struct {
	Name   string           `json:"name,omitempty"`
	Fields map[string]fsVal `json:"fields"`
}

func vs(s string) fsVal { return fsVal{S: &s} }
func vi(n int64) fsVal  { s := strconv.FormatInt(n, 10); return fsVal{I: &s} }
func vb(b bool) fsVal   { return fsVal{B: &b} }
func vy(b []byte) fsVal { s := base64.StdEncoding.EncodeToString(b); return fsVal{Y: &s} }

func getS(f map[string]fsVal, k string) string {
	if v, ok := f[k]; ok && v.S != nil {
		return *v.S
	}
	return ""
}

func getI(f map[string]fsVal, k string) int64 {
	if v, ok := f[k]; ok && v.I != nil {
		n, _ := strconv.ParseInt(*v.I, 10, 64)
		return n
	}
	return 0
}

func getB(f map[string]fsVal, k string) bool {
	if v, ok := f[k]; ok && v.B != nil {
		return *v.B
	}
	return false
}

type remoteFile struct {
	ID       string
	Path     string
	Hash     string
	Size     int64
	Modified int64 // unix ms
	Chunks   int
	Deleted  bool
}

func parseDoc(d fsDoc) remoteFile {
	id := d.Name[strings.LastIndex(d.Name, "/")+1:]
	f := d.Fields
	return remoteFile{
		ID:       id,
		Path:     strings.ReplaceAll(getS(f, "path"), "\\", "/"),
		Hash:     getS(f, "hash"),
		Size:     getI(f, "size"),
		Modified: getI(f, "modified"),
		Chunks:   int(getI(f, "chunks")),
		Deleted:  getB(f, "deleted"),
	}
}

// ---------- App ----------

type stEntry struct {
	Hash string `json:"hash"`
	Size int64  `json:"size"`
	Mod  int64  `json:"mod"`
}

type localFile struct {
	Full string
	Size int64
	Mod  int64
	Hash string
}

type App struct {
	cfg       Config
	root      string
	statePath string
	base      string
	maxBytes  int64
	http      *http.Client
	token     string
	exp       time.Time
	state     map[string]*stEntry
	skipped   map[string]bool
	dirty     bool
}

func short(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return s
}

func (a *App) login() error {
	body, _ := json.Marshal(map[string]interface{}{
		"email": a.cfg.Email, "password": a.cfg.Password, "returnSecureToken": true,
	})
	u := "https://identitytoolkit.googleapis.com/v1/accounts:signInWithPassword?key=" + url.QueryEscape(a.cfg.APIKey)
	resp, err := a.http.Post(u, "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return fmt.Errorf("login failed: %s", short(b))
	}
	var r struct {
		IDToken   string `json:"idToken"`
		ExpiresIn string `json:"expiresIn"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return err
	}
	secs, _ := strconv.Atoi(r.ExpiresIn)
	if secs <= 240 {
		secs = 3600
	}
	a.token = r.IDToken
	a.exp = time.Now().Add(time.Duration(secs-120) * time.Second)
	return nil
}

func (a *App) call(method, u string, in, out interface{}) error {
	var data []byte
	if in != nil {
		var err error
		data, err = json.Marshal(in)
		if err != nil {
			return err
		}
	}
	for attempt := 0; attempt < 2; attempt++ {
		if a.token == "" || time.Now().After(a.exp) {
			if err := a.login(); err != nil {
				return err
			}
		}
		req, err := http.NewRequest(method, u, bytes.NewReader(data))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+a.token)
		if in != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := a.http.Do(req)
		if err != nil {
			return err
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode == 401 && attempt == 0 {
			a.token = ""
			continue
		}
		if resp.StatusCode >= 300 {
			return fmt.Errorf("%s failed (%d): %s", method, resp.StatusCode, short(b))
		}
		if out != nil && len(b) > 0 {
			return json.Unmarshal(b, out)
		}
		return nil
	}
	return fmt.Errorf("login failed")
}

// ---------- Paths and local scan ----------

func (a *App) safe(rel string) (string, bool) {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.ContainsAny(rel, `:*?"<>|`) {
		return "", false
	}
	for _, part := range strings.Split(rel, "/") {
		if part == "" || strings.HasPrefix(part, ".") {
			return "", false
		}
	}
	return filepath.Join(a.root, filepath.FromSlash(rel)), true
}

func skipName(n string) bool {
	l := strings.ToLower(n)
	return strings.HasPrefix(n, "~$") || strings.HasPrefix(n, ".") ||
		strings.HasSuffix(l, ".tmp") || strings.HasSuffix(l, ".part") ||
		l == "thumbs.db" || l == "desktop.ini"
}

func hashFile(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (a *App) scan() (map[string]*localFile, map[string]bool, error) {
	local := map[string]*localFile{}
	busy := map[string]bool{}
	err := filepath.Walk(a.root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		name := info.Name()
		if info.IsDir() {
			if p != a.root && strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if skipName(name) {
			return nil
		}
		r, e := filepath.Rel(a.root, p)
		if e != nil {
			return nil
		}
		rel := filepath.ToSlash(r)
		if info.Size() > a.maxBytes {
			busy[rel] = true
			if !a.skipped[rel] {
				a.skipped[rel] = true
				log.Printf("Skipped (too big, limit %d MB): %s", a.cfg.MaxFileMB, rel)
			}
			return nil
		}
		if time.Since(info.ModTime()) < 3*time.Second {
			busy[rel] = true // file is still changing
			return nil
		}
		lf := &localFile{Full: p, Size: info.Size(), Mod: info.ModTime().UnixMilli()}
		if st := a.state[rel]; st != nil && st.Size == lf.Size && st.Mod == lf.Mod {
			lf.Hash = st.Hash
		} else {
			h, e := hashFile(p)
			if e != nil {
				busy[rel] = true // maybe the file is open in another program
				return nil
			}
			lf.Hash = h
		}
		local[rel] = lf
		return nil
	})
	return local, busy, err
}

// ---------- Remote operations ----------

func (a *App) listRemote() (map[string]remoteFile, error) {
	out := map[string]remoteFile{}
	token := ""
	for {
		u := a.base + "/files?pageSize=300"
		if token != "" {
			u += "&pageToken=" + url.QueryEscape(token)
		}
		var resp struct {
			Documents []fsDoc `json:"documents"`
			Next      string  `json:"nextPageToken"`
		}
		if err := a.call("GET", u, nil, &resp); err != nil {
			return nil, err
		}
		for _, d := range resp.Documents {
			r := parseDoc(d)
			if _, ok := a.safe(r.Path); !ok {
				continue
			}
			out[r.Path] = r
		}
		if resp.Next == "" {
			break
		}
		token = resp.Next
	}
	return out, nil
}

func (a *App) chunkURL(id string, i int) string {
	return fmt.Sprintf("%s/files/%s/chunks/%05d", a.base, url.PathEscape(id), i)
}

func (a *App) upload(rel string, lf *localFile, existing *remoteFile) error {
	data, err := os.ReadFile(lf.Full)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])

	var zb bytes.Buffer
	zw := gzip.NewWriter(&zb)
	zw.Write(data)
	zw.Close()
	z := zb.Bytes()
	n := (len(z) + chunkSize - 1) / chunkSize
	if n == 0 {
		n = 1
	}

	id, old := "", 0
	if existing != nil {
		id, old = existing.ID, existing.Chunks
	} else {
		s := sha1.Sum([]byte(rel))
		id = hex.EncodeToString(s[:])
	}

	for i := 0; i < n; i++ {
		end := (i + 1) * chunkSize
		if end > len(z) {
			end = len(z)
		}
		doc := fsDoc{Fields: map[string]fsVal{"data": vy(z[i*chunkSize : end])}}
		if err := a.call("PATCH", a.chunkURL(id, i), doc, nil); err != nil {
			return err
		}
	}
	for i := n; i < old; i++ {
		a.call("DELETE", a.chunkURL(id, i), nil, nil)
	}
	meta := fsDoc{Fields: map[string]fsVal{
		"path":     vs(rel),
		"hash":     vs(hash),
		"size":     vi(int64(len(data))),
		"modified": vi(lf.Mod),
		"updated":  vi(time.Now().UnixMilli()),
		"chunks":   vi(int64(n)),
		"deleted":  vb(false),
		"source":   vs("pc"),
	}}
	if err := a.call("PATCH", a.base+"/files/"+url.PathEscape(id), meta, nil); err != nil {
		return err
	}
	a.state[rel] = &stEntry{Hash: hash, Size: lf.Size, Mod: lf.Mod}
	a.dirty = true
	log.Printf("Uploaded: %s", rel)
	return nil
}

func (a *App) download(rd remoteFile, rel string) error {
	full, ok := a.safe(rel)
	if !ok {
		return fmt.Errorf("bad path: %s", rel)
	}
	var buf bytes.Buffer
	for i := 0; i < rd.Chunks; i++ {
		var d fsDoc
		if err := a.call("GET", a.chunkURL(rd.ID, i), nil, &d); err != nil {
			return err
		}
		v, ok := d.Fields["data"]
		if !ok || v.Y == nil {
			return fmt.Errorf("chunk %d is missing", i)
		}
		raw, err := base64.StdEncoding.DecodeString(*v.Y)
		if err != nil {
			return err
		}
		buf.Write(raw)
	}
	zr, err := gzip.NewReader(&buf)
	if err != nil {
		return err
	}
	data, err := io.ReadAll(zr)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != rd.Hash {
		return fmt.Errorf("file is damaged (hash is different): %s", rel)
	}
	if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
		return err
	}
	tmp := full + ".part"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return err
	}
	mt := time.Now()
	if rd.Modified > 0 {
		mt = time.UnixMilli(rd.Modified)
	}
	os.Chtimes(tmp, mt, mt)
	if err := os.Rename(tmp, full); err != nil {
		os.Remove(tmp)
		return err
	}
	info, err := os.Stat(full)
	if err != nil {
		return err
	}
	a.state[rel] = &stEntry{Hash: rd.Hash, Size: info.Size(), Mod: info.ModTime().UnixMilli()}
	a.dirty = true
	log.Printf("Downloaded: %s", rel)
	return nil
}

func (a *App) markDeleted(rd remoteFile, rel string) error {
	for i := 0; i < rd.Chunks; i++ {
		a.call("DELETE", a.chunkURL(rd.ID, i), nil, nil)
	}
	meta := fsDoc{Fields: map[string]fsVal{
		"path":     vs(rel),
		"hash":     vs(""),
		"size":     vi(0),
		"modified": vi(0),
		"updated":  vi(time.Now().UnixMilli()),
		"chunks":   vi(0),
		"deleted":  vb(true),
		"source":   vs("pc"),
	}}
	if err := a.call("PATCH", a.base+"/files/"+url.PathEscape(rd.ID), meta, nil); err != nil {
		return err
	}
	delete(a.state, rel)
	a.dirty = true
	log.Printf("Deleted on server: %s", rel)
	return nil
}

// Deleted files go to the .deleted folder, so nothing is lost by mistake.
func (a *App) trash(rel, full string) error {
	dest := filepath.Join(a.root, ".deleted",
		time.Now().Format("20060102-150405")+"_"+strings.ReplaceAll(rel, "/", "_"))
	if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
		return err
	}
	if err := os.Rename(full, dest); err != nil {
		return err
	}
	delete(a.state, rel)
	a.dirty = true
	log.Printf("Deleted here (moved to .deleted): %s", rel)
	return nil
}

func (a *App) keepConflictCopy(rel, full string) {
	ext := filepath.Ext(full)
	base := strings.TrimSuffix(full, ext)
	dest := base + " (conflict " + time.Now().Format("20060102-150405") + ")" + ext
	if err := os.Rename(full, dest); err == nil {
		log.Printf("Conflict. Your old file was saved as: %s", filepath.Base(dest))
	}
}

// ---------- Sync ----------

func (a *App) sync() error {
	remote, err := a.listRemote()
	if err != nil {
		return err
	}
	local, busy, err := a.scan()
	if err != nil {
		return err
	}

	for rel, lf := range local {
		rd, inRemote := remote[rel]
		st := a.state[rel]
		var e error
		switch {
		case !inRemote:
			e = a.upload(rel, lf, nil)
		case rd.Deleted:
			if st != nil && st.Hash == lf.Hash {
				e = a.trash(rel, lf.Full)
			} else {
				e = a.upload(rel, lf, &rd)
			}
		case rd.Hash == lf.Hash:
			if st == nil || st.Hash != lf.Hash || st.Mod != lf.Mod || st.Size != lf.Size {
				a.state[rel] = &stEntry{Hash: lf.Hash, Size: lf.Size, Mod: lf.Mod}
				a.dirty = true
			}
		default:
			localChanged := st == nil || st.Hash != lf.Hash
			remoteChanged := st == nil || st.Hash != rd.Hash
			switch {
			case localChanged && !remoteChanged:
				e = a.upload(rel, lf, &rd)
			case remoteChanged && !localChanged:
				e = a.download(rd, rel)
			default: // both changed: the newer one wins, the other is kept as a copy
				if lf.Mod >= rd.Modified {
					e = a.upload(rel, lf, &rd)
				} else {
					a.keepConflictCopy(rel, lf.Full)
					delete(a.state, rel)
					e = a.download(rd, rel)
				}
			}
		}
		if e != nil {
			log.Printf("Error with %s: %v", rel, e)
		}
	}

	for rel, rd := range remote {
		if _, ok := local[rel]; ok || busy[rel] {
			continue
		}
		st := a.state[rel]
		var e error
		switch {
		case rd.Deleted:
			if st != nil {
				delete(a.state, rel)
				a.dirty = true
			}
		case st != nil && st.Hash == rd.Hash:
			e = a.markDeleted(rd, rel) // you deleted it on the computer
		default:
			e = a.download(rd, rel)
		}
		if e != nil {
			log.Printf("Error with %s: %v", rel, e)
		}
	}

	for rel := range a.state {
		if _, ok := local[rel]; ok || busy[rel] {
			continue
		}
		if _, ok := remote[rel]; !ok {
			delete(a.state, rel)
			a.dirty = true
		}
	}

	if a.dirty {
		a.saveState()
		a.dirty = false
	}
	return nil
}

func (a *App) loadState() {
	a.state = map[string]*stEntry{}
	if b, err := os.ReadFile(a.statePath); err == nil {
		json.Unmarshal(b, &a.state)
		if a.state == nil {
			a.state = map[string]*stEntry{}
		}
	}
}

func (a *App) saveState() {
	b, err := json.Marshal(a.state)
	if err == nil {
		os.WriteFile(a.statePath, b, 0644)
	}
}

// ---------- main ----------

func waitKey() {
	fmt.Println("\nPress Enter to close.")
	bufio.NewReader(os.Stdin).ReadString('\n')
}

func main() {
	exe, _ := os.Executable()
	dir := filepath.Dir(exe)

	logPath := filepath.Join(dir, "sync.log")
	if info, err := os.Stat(logPath); err == nil && info.Size() > 1024*1024 {
		os.Remove(logPath)
	}
	if lf, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644); err == nil {
		log.SetOutput(io.MultiWriter(os.Stdout, lf))
	}
	log.SetFlags(log.Ldate | log.Ltime)

	cfg, err := loadConfig(filepath.Join(dir, "config.json"))
	if err != nil {
		log.Println(err)
		waitKey()
		return
	}
	if err := os.MkdirAll(cfg.Folder, 0755); err != nil {
		log.Printf("Cannot create the folder %s: %v", cfg.Folder, err)
		waitKey()
		return
	}

	a := &App{
		cfg:       cfg,
		root:      filepath.Clean(cfg.Folder),
		statePath: filepath.Join(dir, "state.json"),
		base:      "https://firestore.googleapis.com/v1/projects/" + url.PathEscape(cfg.ProjectID) + "/databases/(default)/documents",
		maxBytes:  int64(cfg.MaxFileMB) * 1024 * 1024,
		http:      &http.Client{Timeout: 120 * time.Second},
		skipped:   map[string]bool{},
	}
	a.loadState()

	log.Printf("PhoneSync started. Folder: %s", a.root)
	for {
		if err := a.sync(); err != nil {
			log.Printf("Sync error: %v", err)
		}
		time.Sleep(time.Duration(cfg.IntervalSeconds) * time.Second)
	}
}
