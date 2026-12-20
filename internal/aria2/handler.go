// Package aria2 为媒体管理器提供共用的 XML-RPC 和 JSON-RPC 下载接口。
package aria2

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"strings"
	"time"

	"github.com/turygo/cd211/internal/authn"
	"github.com/turygo/cd211/internal/domain"
	"github.com/turygo/cd211/internal/fsafe"
	"github.com/turygo/cd211/internal/logging"
	"github.com/turygo/cd211/internal/rpckey"
	"github.com/turygo/cd211/internal/store"
	"github.com/turygo/cd211/internal/submission"
)

type handler struct {
	repo   *store.Store
	submit *submission.Service
	files  *fsafe.Verifier
	clock  submission.Clock
	wake   submission.Waker
	limit  int
}

func New(repo *store.Store, submit *submission.Service, files *fsafe.Verifier, clock submission.Clock, wake submission.Waker, limit int) http.Handler {
	return &handler{repo, submit, files, clock, wake, limit}
}

var (
	badParams   = &fault{-32602, "Invalid params"}
	missing     = &fault{1, "GID not found"}
	unavailable = &fault{1, "Task unavailable"}
)

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	xmlMode := r.PathValue("protocol") == "rpc"
	if !xmlMode && r.PathValue("protocol") != "jsonrpc" {
		http.NotFound(w, r)
		return
	}
	serveRPC(w, r, xmlMode, int64(base64.StdEncoding.EncodedLen(h.limit))+(128<<10), func(method string, p []any) (any, *fault) {
		ctx := r.Context()
		logging.SetAuthAttempt(r, "aria2", "rpc_secret")
		if len(p) == 0 || !strings.HasPrefix(text(p[0]), "token:") {
			return nil, &fault{1, "Unauthorized"}
		}
		key, err := h.repo.GetRPCSecret(ctx)
		if err != nil || !rpckey.Verify(rpckey.Secret(strings.TrimPrefix(text(p[0]), "token:")), key.Digest) {
			return nil, &fault{1, "Unauthorized"}
		}
		logging.SetAuthSuccess(r, authn.Principal{Kind: authn.RPCClientPrincipal, Method: authn.RPCSecretMethod})
		name, ok := submission.CanonicalCategory(r.PathValue("category"), false)
		if !ok {
			return nil, badParams
		}
		cat, err := h.repo.GetCategory(ctx, name)
		if err != nil || !cat.Enabled {
			return nil, &fault{1, "Category unavailable"}
		}
		return h.call(ctx, cat, xmlMode, method, p[1:])
	})
}

func text(v any) string { s, _ := v.(string); return s }
func number(v any) (int, bool) {
	n, ok := v.(float64)
	return int(n), ok && n >= -2147483648 && n <= 2147483647 && float64(int(n)) == n
}
func fieldNames(p []any) ([]string, bool) {
	if len(p) == 0 {
		return nil, true
	}
	keys, ok := p[0].([]any)
	if len(p) != 1 || !ok {
		return nil, false
	}
	names := make([]string, 0, len(keys))
	for _, k := range keys {
		if text(k) == "" {
			return nil, false
		}
		names = append(names, text(k))
	}
	return names, true
}

func (h *handler) call(ctx context.Context, cat domain.Category, xmlMode bool, method string, p []any) (any, *fault) {
	switch method {
	case "aria2.getVersion":
		if len(p) != 0 {
			return nil, badParams
		}
		return map[string]any{"version": "1.37.0", "enabledFeatures": []any{"BitTorrent", "XML-RPC"}}, nil
	case "aria2.getGlobalOption":
		if len(p) != 0 {
			return nil, badParams
		}
		return map[string]any{"dir": cat.SavePath}, nil
	case "aria2.addUri", "aria2.addTorrent":
		return h.add(ctx, cat, xmlMode, method, p)
	case "aria2.tellActive", "aria2.tellWaiting", "aria2.tellStopped":
		return h.list(ctx, cat.Name, xmlMode, method, p)
	case "aria2.tellStatus", "aria2.getFiles", "aria2.forceRemove", "aria2.removeDownloadResult", "aria2.forcePause", "aria2.pause", "aria2.unpause", "aria2.changeOption":
	default:
		return nil, &fault{-32601, "Method not found"}
	}
	if len(p) == 0 || len(text(p[0])) != 16 {
		return nil, badParams
	}
	task, err := h.repo.AriaTask(ctx, cat.Name, text(p[0]))
	if errors.Is(err, store.ErrNotFound) {
		return nil, missing
	}
	if err != nil {
		return nil, unavailable
	}
	if method == "aria2.tellStatus" || method == "aria2.getFiles" {
		keys, ok := fieldNames(p[1:])
		if !ok {
			return nil, badParams
		}
		if method == "aria2.getFiles" {
			if len(p) != 1 {
				return nil, badParams
			}
			keys = []string{"files"}
		}
		view, err := h.view(ctx, task, xmlMode, keys)
		if err != nil {
			return nil, unavailable
		}
		if method == "aria2.getFiles" {
			return view["files"], nil
		}
		return view, nil
	}
	if method == "aria2.changeOption" {
		return h.changeDir(ctx, cat, task, p[1:])
	}
	if len(p) != 1 {
		return nil, badParams
	}
	result := task.GID
	now := h.clock.Now().UTC()
	switch method {
	case "aria2.removeDownloadResult":
		if !task.Download.State.Terminal() {
			return nil, unavailable
		}
		result = "OK"
		err = h.repo.AriaRemove(ctx, task, now)
	case "aria2.forceRemove":
		err = h.repo.AriaRemove(ctx, task, now)
	case "aria2.pause", "aria2.forcePause":
		err = h.repo.AriaPause(ctx, task, now)
	case "aria2.unpause":
		err = h.repo.AriaStart(ctx, task, now)
	}
	if err != nil {
		return nil, unavailable
	}
	h.wake.Wake()
	return result, nil
}

func (h *handler) list(ctx context.Context, category string, xmlMode bool, method string, p []any) (any, *fault) {
	offset, count := 0, 0
	if method != "aria2.tellActive" {
		if len(p) < 2 {
			return nil, badParams
		}
		var ok bool
		offset, ok = number(p[0])
		if !ok {
			return nil, badParams
		}
		count, ok = number(p[1])
		if !ok || count < 0 {
			return nil, badParams
		}
		p = p[2:]
	}
	keys, ok := fieldNames(p)
	if !ok {
		return nil, badParams
	}
	tasks, err := h.repo.AriaList(ctx, category)
	if err != nil {
		return nil, unavailable
	}
	matches := tasks[:0]
	for _, t := range tasks {
		// Arr 会继续导入缓存中处于 importPending 的暂停任务。历史任务只允许按 GID 查询。
		if xmlMode && t.Legacy {
			continue
		}
		status := statusOf(t.Download, holdRename(t, xmlMode))
		bucket := "aria2.tellWaiting"
		switch status {
		case "active":
			bucket = "aria2.tellActive"
		case "complete", "error", "removed":
			bucket = "aria2.tellStopped"
		}
		if method == bucket {
			matches = append(matches, t)
		}
	}
	step := 1
	if method == "aria2.tellActive" {
		count = len(matches)
	} else if offset < 0 {
		offset += len(matches)
		step = -1
	}
	out := make([]any, 0, min(count, len(matches)))
	for i := offset; i >= 0 && i < len(matches) && len(out) < count; i += step {
		v, err := h.view(ctx, matches[i], xmlMode, keys)
		if err != nil {
			return nil, unavailable
		}
		out = append(out, v)
	}
	return out, nil
}

// 旧任务已由 AutoBangumi 改名，重复套用集数偏移会把 S02E13 改成 S02E01。
// 保留文件、进度和 GID，仅将其排除在客户端的自动改名循环之外。
func holdRename(t store.AriaTask, xmlMode bool) bool {
	return !xmlMode && t.Legacy && t.Download.State == domain.StateCompleted && strings.Contains(","+t.Download.Tags+",", ",ab:renamed,")
}

func (h *handler) view(ctx context.Context, t store.AriaTask, xmlMode bool, keys []string) (map[string]any, error) {
	view, err := taskView(ctx, h.repo, t.Download, t.GID, xmlMode && t.Legacy, keys)
	if err != nil {
		return nil, err
	}
	if holdRename(t, xmlMode) {
		if _, ok := view["status"]; ok {
			view["status"] = "paused"
		}
	}
	// AutoBangumi 从 dir 识别剧名和季度，并按文件相对路径完成改名。
	// 旧任务的成品保留在原工作区，避免二次移动。
	if !xmlMode && !t.Legacy {
		if _, ok := view["dir"]; ok {
			view["dir"] = t.Download.SavePath
		}
	}
	if t.Dir == "" {
		return view, nil
	}
	if _, ok := view["dir"]; ok {
		view["dir"] = t.Dir
	}
	root := t.Download.SavePath
	if t.Legacy && t.Download.WorkspacePath != "" {
		root = t.Download.WorkspacePath
	}
	files, _ := view["files"].([]any)
	for _, raw := range files {
		f := raw.(map[string]any)
		rel, err := filepath.Rel(root, text(f["path"]))
		if err != nil || !filepath.IsLocal(rel) {
			return nil, store.ErrInvalidTransition
		}
		f["path"] = filepath.Join(t.Dir, rel)
	}
	return view, nil
}

func (h *handler) directory(cat domain.Category, value string) (string, bool) {
	if !filepath.IsAbs(value) {
		return "", false
	}
	dir, _, err := h.files.ResolveSaveRoot(filepath.Clean(value))
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(cat.SavePath, dir)
	return dir, err == nil && filepath.IsLocal(rel)
}

func (h *handler) changeDir(ctx context.Context, cat domain.Category, t store.AriaTask, p []any) (any, *fault) {
	if len(p) != 1 {
		return nil, badParams
	}
	opts, ok := p[0].(map[string]any)
	if !ok || len(opts) != 1 {
		return nil, badParams
	}
	dir, valid := h.directory(cat, text(opts["dir"]))
	if !valid {
		return nil, badParams
	}
	if t.Download.State != domain.StateCompleted {
		if _, err := h.files.PrepareSaveRoot(dir); err != nil {
			return nil, unavailable
		}
		if err := h.repo.AriaSetSavePath(ctx, t, dir, h.clock.Now().UTC()); err != nil {
			return nil, unavailable
		}
		return "OK", nil
	}
	// AutoBangumi 先移动文件再提交目录。只校验新位置，不改变旧工作区的删除边界。
	v, err := h.view(ctx, t, false, nil)
	if err != nil {
		return nil, unavailable
	}
	files, _ := v["files"].([]any)
	if len(files) == 0 {
		return nil, unavailable
	}
	for _, raw := range files {
		f := raw.(map[string]any)
		rel, err := filepath.Rel(text(v["dir"]), text(f["path"]))
		if err != nil || !filepath.IsLocal(rel) {
			return nil, unavailable
		}
		path := filepath.Join(dir, rel)
		exists, err := h.files.InspectCandidate(filepath.Dir(path), filepath.Base(path))
		if err != nil || !exists {
			return nil, unavailable
		}
	}
	if err := h.repo.AriaMoved(ctx, t, dir); err != nil {
		return nil, unavailable
	}
	return "OK", nil
}

func (h *handler) add(ctx context.Context, cat domain.Category, xmlMode bool, method string, p []any) (any, *fault) {
	if len(p) == 0 {
		return nil, badParams
	}
	source := p[0]
	p = p[1:]
	if method == "aria2.addTorrent" && len(p) > 0 {
		uris, ok := p[0].([]any)
		if !ok || len(uris) != 0 {
			return nil, badParams
		}
		p = p[1:]
	}
	var options submission.Options
	if len(p) > 0 {
		opts, ok := p[0].(map[string]any)
		if !ok || len(p) > 1 {
			return nil, badParams
		}
		for key, value := range opts {
			if key != "dir" {
				return nil, badParams
			}
			dir, valid := h.directory(cat, text(value))
			if !valid {
				return nil, badParams
			}
			options.SavePath, options.SavePathSet = dir, true
		}
	}
	var data []byte
	var magnet string
	var err error
	if method == "aria2.addTorrent" {
		data, err = base64.StdEncoding.DecodeString(text(source))
	} else {
		uris, ok := source.([]any)
		if !ok || len(uris) != 1 {
			return nil, badParams
		}
		uri := text(uris[0])
		switch {
		case strings.HasPrefix(strings.ToLower(uri), "magnet:?"):
			magnet = uri
		case strings.HasPrefix(uri, "https://") || strings.HasPrefix(uri, "http://"):
			data, err = fetchMetadata(ctx, uri, h.limit)
		default:
			return nil, badParams
		}
	}
	if err != nil || len(data) > h.limit {
		return nil, &fault{1, "Invalid torrent metadata"}
	}
	var d domain.Download
	var created bool
	if magnet != "" {
		d, created, err = h.submit.SubmitMagnetWithOptions(ctx, magnet, cat.Name, false, options)
	} else {
		d, created, err = h.submit.SubmitTorrentWithOptions(ctx, data, cat.Name, false, options)
	}
	if err != nil {
		return nil, &fault{1, "Could not submit torrent"}
	}
	if !created && (!xmlMode || d.Category != cat.Name) {
		return nil, &fault{1, "Duplicate torrent"}
	}
	task, err := h.repo.AriaByHash(ctx, cat.Name, d.Hash)
	if err != nil || !task.Download.CreatedAt.Equal(d.CreatedAt) {
		return nil, unavailable
	}
	if task.Legacy {
		return nil, &fault{1, "Duplicate torrent"}
	}
	return task.GID, nil
}

// 只允许读取公网种子元数据，连接时检查实际目标，重定向也执行同一限制。
var torrentClient = &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	var dial net.Dialer
	for _, ip := range ips {
		ip = ip.Unmap()
		if !ip.IsGlobalUnicast() || ip.IsPrivate() || netip.MustParsePrefix("100.64.0.0/10").Contains(ip) {
			continue
		}
		conn, e := dial.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if e == nil {
			return conn, nil
		}
	}
	return nil, errors.New("unreachable torrent source")
}}}

func fetchMetadata(ctx context.Context, uri string, limit int) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, uri, nil)
	if err != nil {
		return nil, err
	}
	resp, err := torrentClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength > int64(limit) {
		return nil, errors.New("torrent metadata unavailable")
	}
	return io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
}
