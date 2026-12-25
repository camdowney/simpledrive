package syncclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"simpledrive/internal/syncproto"
)

// errConflict is the server refusing a change because its side moved since the manifest.
var errConflict = errors.New("changed on the server since the last look")

// errUnauthorized means the device was revoked or its token lost; only a new login fixes it.
var errUnauthorized = errors.New("the server no longer accepts this device; sign in again")

type api struct {
	server string
	token  string
	http   *http.Client
}

func newAPI(server, token string) *api {
	return &api{server: strings.TrimRight(server, "/"), token: token, http: &http.Client{}}
}

func (a *api) do(ctx context.Context, method, path string, q url.Values, body io.Reader, ctype string) (*http.Response, error) {
	u := a.server + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	if a.token != "" {
		req.Header.Set("Authorization", "Bearer "+a.token)
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	return a.http.Do(req)
}

// Any non-2xx is an error; a 409 is errConflict.
func (a *api) call(ctx context.Context, method, path string, q url.Values, in, out any) error {
	var body io.Reader
	ctype := ""
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body, ctype = bytes.NewReader(b), "application/json"
	}
	resp, err := a.do(ctx, method, path, q, body, ctype)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := statusErr(resp); err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// codeError is a login whose password was right but which still needs an authenticator app code.
type codeError string

func (e codeError) Error() string { return string(e) }

func statusErr(resp *http.Response) error {
	if resp.StatusCode < 300 {
		return nil
	}
	if resp.StatusCode == http.StatusConflict {
		return errConflict
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	var j struct {
		Error    string
		NeedCode bool
	}
	msg := strings.TrimSpace(string(b))
	if json.Unmarshal(b, &j) == nil && j.Error != "" {
		msg = j.Error
	}
	if j.NeedCode {
		return codeError(msg)
	}
	if resp.StatusCode == http.StatusUnauthorized && resp.Request.URL.Path != "/api/sync/login" {
		return errUnauthorized
	}
	if msg == "" {
		msg = resp.Status
	}
	return errors.New(msg)
}

func (a *api) login(ctx context.Context, username, password, code, device string) (string, error) {
	var out struct{ Token string }
	in := map[string]string{"username": username, "password": password, "code": code, "device": device}
	if err := a.call(ctx, http.MethodPost, "/api/sync/login", nil, in, &out); err != nil {
		return "", err
	}
	return out.Token, nil
}

// errNoBinary is a server from before self-update, which has no binary to offer.
var errNoBinary = errors.New("this server doesn't offer updates")

func (a *api) binaryInfo(ctx context.Context) (syncproto.BinaryInfo, error) {
	var out syncproto.BinaryInfo
	resp, err := a.do(ctx, http.MethodGet, "/api/sync/binary", url.Values{"info": {"1"}}, nil, "")
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return out, errNoBinary
	}
	if err := statusErr(resp); err != nil {
		return out, err
	}
	return out, json.NewDecoder(resp.Body).Decode(&out)
}

func (a *api) binary(ctx context.Context, w io.Writer) (hash string, err error) {
	resp, err := a.do(ctx, http.MethodGet, "/api/sync/binary", nil, nil, "")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if err := statusErr(resp); err != nil {
		return "", err
	}
	_, err = io.Copy(w, resp.Body)
	return resp.Header.Get("X-Sync-Binary-Hash"), err
}

func (a *api) manifest(ctx context.Context) (map[string]syncproto.Entry, uint64, error) {
	resp, err := a.do(ctx, http.MethodGet, "/api/sync/manifest", nil, nil, "")
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if err := statusErr(resp); err != nil {
		return nil, 0, err
	}
	if v := resp.Header.Get("X-Sync-Version"); v != strconv.Itoa(syncproto.Version) {
		return nil, 0, fmt.Errorf("server speaks sync protocol %q, this client %d; update both to the same release", v, syncproto.Version)
	}
	gen, _ := strconv.ParseUint(resp.Header.Get("X-Sync-Gen"), 10, 64)
	out := map[string]syncproto.Entry{}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var line syncproto.ManifestLine
		if err := json.Unmarshal(sc.Bytes(), &line); err != nil {
			return nil, 0, fmt.Errorf("manifest: %w", err)
		}
		if line.End {
			return out, gen, nil
		}
		out[line.Path] = line.Entry
	}
	if err := sc.Err(); err != nil {
		return nil, 0, fmt.Errorf("manifest: %w", err)
	}
	return nil, 0, errors.New("manifest was cut short; the server could not read part of the drive")
}

// wait blocks until the server's change gen differs from gen, or the server's own timeout.
func (a *api) wait(ctx context.Context, gen uint64, have bool) (uint64, error) {
	q := url.Values{}
	if have {
		q.Set("gen", strconv.FormatUint(gen, 10))
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var out struct{ Gen uint64 }
	err := a.call(ctx, http.MethodGet, "/api/sync/wait", q, nil, &out)
	return out.Gen, err
}

// The caller closes the body.
func (a *api) download(ctx context.Context, p string, offset int64) (*http.Response, error) {
	u := a.server + "/api/sync/file?" + url.Values{"path": {p}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, err
	}
	if err := statusErr(resp); err != nil {
		resp.Body.Close()
		return nil, err
	}
	return resp, nil
}

func (a *api) uploadOffset(ctx context.Context, id string) (int64, error) {
	var out struct{ Offset int64 }
	err := a.call(ctx, http.MethodGet, "/api/sync/upload", url.Values{"id": {id}}, nil, &out)
	return out.Offset, err
}

// uploadChunk appends chunk at offset; on a mismatch it returns where the server actually is.
func (a *api) uploadChunk(ctx context.Context, id string, offset int64, chunk []byte) (int64, error) {
	q := url.Values{"id": {id}, "offset": {strconv.FormatInt(offset, 10)}}
	resp, err := a.do(ctx, http.MethodPost, "/api/sync/upload", q, bytes.NewReader(chunk), "application/octet-stream")
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	var out struct{ Offset int64 }
	if resp.StatusCode == http.StatusConflict {
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			return 0, err
		}
		return out.Offset, nil
	}
	if err := statusErr(resp); err != nil {
		return 0, err
	}
	err = json.NewDecoder(resp.Body).Decode(&out)
	return out.Offset, err
}

func (a *api) commit(ctx context.Context, id, p, base, hash string, mtime int64) (syncproto.Entry, error) {
	var out syncproto.Entry
	in := map[string]any{"id": id, "path": p, "base": base, "hash": hash, "mtime": mtime}
	err := a.call(ctx, http.MethodPost, "/api/sync/commit", nil, in, &out)
	return out, err
}

func (a *api) remove(ctx context.Context, p, base string, expect map[string]string) error {
	in := map[string]any{"path": p, "base": base, "expect": expect}
	return a.call(ctx, http.MethodPost, "/api/sync/delete", nil, in, nil)
}

func (a *api) move(ctx context.Context, from, to, base string) error {
	in := map[string]string{"from": from, "to": to, "base": base}
	return a.call(ctx, http.MethodPost, "/api/sync/move", nil, in, nil)
}

func (a *api) logout(ctx context.Context) error {
	return a.call(ctx, http.MethodPost, "/api/sync/logout", nil, nil, nil)
}

func (a *api) mkdir(ctx context.Context, p string) error {
	return a.call(ctx, http.MethodPost, "/api/sync/mkdir", nil, map[string]string{"path": p}, nil)
}
