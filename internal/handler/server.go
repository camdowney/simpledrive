package handler

import (
	"embed"
	"io/fs"
	"net/http"
	"sync"
	"time"

	"simpledrive/internal/auth"
	"simpledrive/internal/config"
	"simpledrive/internal/s3"
)

type server struct {
	cfg      *config.Config
	sessions *auth.Store
	limiter  *auth.RateLimiter
	webFS    fs.FS
	version  string // fingerprint of the embedded assets, which the service worker caches under
	mux      *http.ServeMux
	thumbs   *thumbCache
	jobs     *jobQueue
	prefsMu  sync.Mutex
	tagsMu   sync.Mutex
	mountsMu sync.Mutex
	sharesMu sync.Mutex
	trashMu  sync.Mutex

	// Guarded by mountsMu and sharesMu: both files are read on the path of every request.
	mountsCache jsonCache[mount]
	sharesCache jsonCache[share]

	// One lock per in-progress upload part, so chunks of one file queue without blocking others.
	partsMu sync.Mutex
	parts   map[string]*sync.Mutex

	s3Mu      sync.Mutex
	s3Clients map[string]*s3.Client

	devicesMu    sync.Mutex
	devicesCache jsonCache[device]

	twoFactorMu    sync.Mutex
	codeFails      int
	codeFailsSince time.Time

	syncSt syncState
}

func New(cfg *config.Config, webFS embed.FS) http.Handler {
	s := &server{
		cfg:       cfg,
		sessions:  auth.NewStore(time.Duration(cfg.SessionHours) * time.Hour),
		limiter:   auth.NewRateLimiter(),
		webFS:     webFS,
		version:   assetVersion(webFS),
		mux:       http.NewServeMux(),
		thumbs:    newThumbCache(cfg.ThumbCacheDir),
		jobs:      newJobQueue(),
		s3Clients: map[string]*s3.Client{},
		parts:     map[string]*sync.Mutex{},
	}
	s.dropOldLogins()
	go s.thumbs.gcLoop()
	go s.trashGCLoop()
	go s.uploadsGCLoop()
	s.jobs.onDone = s.bumpSyncGen

	staticFS, _ := fs.Sub(webFS, "web")
	s.mux.Handle("/static/", s.revalidated(http.FileServer(http.FS(staticFS))))
	s.mux.HandleFunc("/", s.indexHandler)

	s.mux.HandleFunc("/api/auth/login", post(s.loginHandler))
	s.mux.HandleFunc("/api/auth/logout", s.requireAuth(post(s.logoutHandler)))
	s.mux.HandleFunc("/api/auth/status", s.requireAuth(s.statusHandler))

	// The level each route is registered at is what a share link is judged against, not a UI hint.
	s.mux.HandleFunc("/api/files", s.requireAccess(get(s.filesHandler), accessRead))
	s.mux.HandleFunc("/api/files/search", s.requireAccess(get(s.searchHandler), accessRead))
	s.mux.HandleFunc("/api/files/download", s.requireAccess(get(s.downloadHandler), accessRead))
	s.mux.HandleFunc("/api/files/upload", s.requireAccess(post(s.uploadHandler), accessUpload))
	s.mux.HandleFunc("/api/files/upload/chunk", s.requireAccess(post(s.uploadChunkHandler), accessUpload))
	s.mux.HandleFunc("/api/files/upload/status", s.requireAccess(get(s.uploadStatusHandler), accessUpload))
	s.mux.HandleFunc("/api/files/read", s.requireAccess(get(s.readHandler), accessRead))
	s.mux.HandleFunc("/api/files/write", s.requireAccess(post(s.writeHandler), accessWrite))
	s.mux.HandleFunc("/api/files/mkdir", s.requireAccess(post(s.mkdirHandler), accessWrite))
	s.mux.HandleFunc("/api/files/rename", s.requireAccess(post(s.renameHandler), accessWrite))
	s.mux.HandleFunc("/api/files/move", s.requireAccess(post(s.moveHandler), accessWrite))
	s.mux.HandleFunc("/api/files/copy", s.requireAccess(post(s.copyHandler), accessWrite))
	s.mux.HandleFunc("/api/files/delete", s.requireAccess(post(s.deleteHandler), accessWrite))
	s.mux.HandleFunc("/api/files/zip", s.requireAccess(post(s.zipHandler), accessRead))
	s.mux.HandleFunc("/api/files/thumb", s.requireAccess(get(s.thumbHandler), accessRead))
	s.mux.HandleFunc("/api/files/preview", s.requireAccess(get(s.previewHandler), accessRead))
	s.mux.HandleFunc("/api/files/display", s.requireAccess(get(s.displayHandler), accessRead))
	s.mux.HandleFunc("/api/files/meta", s.requireAccess(get(s.metaHandler), accessRead))
	s.mux.HandleFunc("/api/files/size", s.requireAccess(get(s.dirSizeHandler), accessRead))
	s.mux.HandleFunc("/api/files/fixdates", s.requireAccess(post(s.fixDatesHandler), accessWrite))
	s.mux.HandleFunc("/api/files/loudness", s.requireAccess(get(s.loudnessHandler), accessRead))

	s.mux.HandleFunc("/api/media/trim-audio", s.requireAccess(post(s.trimAudioHandler), accessWrite))
	s.mux.HandleFunc("/api/media/trim-preview", s.requireAccess(get(s.trimPreviewHandler), accessWrite))
	s.mux.HandleFunc("/api/media/resize-image", s.requireAccess(post(s.resizeImageHandler), accessWrite))
	s.mux.HandleFunc("/api/media/resize-video", s.requireAccess(post(s.resizeVideoHandler), accessWrite))
	// Owner-only: the queue names paths across the whole drive, not just a share's subtree.
	s.mux.HandleFunc("/api/jobs", s.requireAuth(get(s.jobsHandler)))
	s.mux.HandleFunc("/api/jobs/cancel", s.requireAuth(post(s.jobCancelHandler)))

	// Owner-only: a share link's holder must not put back what the owner deleted.
	s.mux.HandleFunc("/api/trash/restore", s.requireAuth(post(s.trashRestoreHandler)))

	// Turning it off is left to the command line, so a stolen session can't.
	s.mux.HandleFunc("/api/2fa", s.requireAuth(get(s.twoFactorStatusHandler)))
	s.mux.HandleFunc("/api/2fa/start", s.requireAuth(post(s.twoFactorStartHandler)))
	s.mux.HandleFunc("/api/2fa/enable", s.requireAuth(post(s.twoFactorEnableHandler)))

	s.mux.HandleFunc("/api/prefs", s.requireAuth(s.prefsHandler))
	// Owner-only: a share link carries no tags, so its holder never reads or writes this.
	s.mux.HandleFunc("/api/tags", s.requireAuth(s.tagsHandler))
	s.mux.HandleFunc("/api/mounts", s.requireAuth(s.mountsHandler))
	s.mux.HandleFunc("/api/shares", s.requireAuth(s.sharesHandler))
	// Owner-only: a link's holder must not re-key a vault or plant a script in one.
	s.mux.HandleFunc("/api/vault/backup/create", s.requireAuth(post(s.backupVaultCreateHandler)))
	s.mux.HandleFunc("/api/vault/backup/passcode", s.requireAuth(post(s.backupVaultPasscodeHandler)))
	s.mux.HandleFunc("/api/vault/browser-unlock", s.requireAuth(post(s.browserUnlockHandler)))
	s.mux.HandleFunc("/api/vault/script", s.requireAuth(s.vaultScriptHandler))
	// Owner-only: how full the drive is, and what is filling it, is nothing a link speaks for.
	s.mux.HandleFunc("/api/usage", s.requireAuth(get(s.usageHandler)))
	s.mux.HandleFunc("/api/usage/breakdown", s.requireAuth(get(s.breakdownHandler)))
	s.mux.HandleFunc("/api/share/info", s.requireAccess(s.shareInfoHandler, accessInfo))
	s.mux.HandleFunc("/s/", s.shareEntryHandler)

	s.mux.HandleFunc("/api/sync/login", post(s.syncLoginHandler))
	s.mux.HandleFunc("/api/sync/logout", s.requireDevice(post(s.syncLogoutHandler)))
	s.mux.HandleFunc("/api/sync/manifest", s.requireDevice(get(s.syncManifestHandler)))
	s.mux.HandleFunc("/api/sync/wait", s.requireDevice(get(s.syncWaitHandler)))
	s.mux.HandleFunc("/api/sync/file", s.requireDevice(get(s.syncFileHandler)))
	s.mux.HandleFunc("/api/sync/upload", s.requireDevice(s.syncUploadHandler))
	s.mux.HandleFunc("/api/sync/commit", s.requireDevice(post(s.syncCommitHandler)))
	s.mux.HandleFunc("/api/sync/delete", s.requireDevice(post(s.syncDeleteHandler)))
	s.mux.HandleFunc("/api/sync/move", s.requireDevice(post(s.syncMoveHandler)))
	s.mux.HandleFunc("/api/sync/mkdir", s.requireDevice(post(s.syncMkdirHandler)))
	s.mux.HandleFunc("/api/sync/binary", s.requireDevice(get(s.syncBinaryHandler)))

	// Root scope, so one worker covers the whole app; the version query busts it per build.
	s.mux.HandleFunc("/sw.js", s.serviceWorkerHandler)

	return s.securityHeaders(refuseOtherSites(compress(s.bumpOnWrite(s.mux))))
}

// Restrictive CSP: script-src 'self' blocks uploaded-file XSS; 'unsafe-eval' is for the editor.
func (s *server) securityHeaders(next http.Handler) http.Handler {
	const csp = "default-src 'self'; " +
		"script-src 'self' 'unsafe-eval'; " +
		"style-src 'self' 'unsafe-inline'; " +
		"img-src 'self' data: blob:; " +
		"media-src 'self' blob:; " +
		"font-src 'self' data:; " +
		"object-src 'none'; " +
		// blob: frames render vault PDFs, which are decrypted in the page and never fetched.
		"frame-src 'self' blob:; " +
		"base-uri 'self'; " +
		"form-action 'self'; " +
		"frame-ancestors 'self'"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "SAMEORIGIN")
		h.Set("Referrer-Policy", "no-referrer")
		if s.secureRequest(r) {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		next.ServeHTTP(w, r)
	})
}

func (s *server) indexHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	s.serveIndex(w)
}

func (s *server) serveIndex(w http.ResponseWriter) {
	data, err := fs.ReadFile(s.webFS, "web/index.html")
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("ETag", `"`+s.version+`"`)
	w.Header().Set("Cache-Control", "no-cache")
	w.Write(data)
}
