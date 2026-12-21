package backend

import "net/http"

func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /System/Info/Public", a.handleSystemInfoPublic)
	mux.HandleFunc("GET /System/Info", a.withContext(a.requireAuth(a.handleSystemInfo)))
	mux.HandleFunc("GET /System/Endpoint", a.withContext(a.handleSystemEndpoint))
	mux.HandleFunc("GET /System/Ping", a.withContext(a.handleSystemPing))
	mux.HandleFunc("POST /System/Ping", a.withContext(a.handleSystemPing))

	mux.HandleFunc("POST /Users/AuthenticateByName", a.withContext(a.handleAuthenticateByName))
	mux.HandleFunc("GET /Users/Public", a.withContext(a.handleUsersPublic))
	mux.HandleFunc("GET /Users/Me", a.withContext(a.requireAuth(a.handleUserObject)))
	mux.HandleFunc("GET /Users/{userId}", a.withContext(a.requireAuth(a.handleUserObject)))
	mux.HandleFunc("GET /Users/{userId}/Views", a.withContext(a.requireAuth(a.handleUserViews)))
	mux.HandleFunc("GET /Users/{userId}/GroupingOptions", a.withContext(a.requireAuth(a.handleUserGroupingOptions)))
	mux.HandleFunc("POST /Users/{userId}/Configuration", a.withContext(a.requireAuth(a.handleUserConfiguration)))
	mux.HandleFunc("POST /Users/{userId}/Policy", a.withContext(a.requireAuth(a.handleUserPolicy)))
	a.registerMediaRoutes(mux)
	a.registerLibraryAndImageRoutes(mux)
	a.registerSessionAndUserStateRoutes(mux)
	a.registerClientPreferencesRoutes(mux)

	mux.HandleFunc("POST /admin/api/logout", a.withContext(a.requireAuth(a.handleAdminLogout)))
	mux.HandleFunc("GET /admin/api/client-info", a.withContext(a.requireAdmin(a.handleAdminClientInfo)))
	mux.HandleFunc("GET /admin/api/status", a.withContext(a.requireAdmin(a.handleAdminStatus)))
	mux.HandleFunc("GET /admin/api/playback/active", a.withContext(a.requireAdmin(a.handleAdminPlaybackActive)))
	mux.HandleFunc("GET /admin/api/upstream-activity", a.withContext(a.requireAdmin(a.handleAdminUpstreamActivity)))
	mux.HandleFunc("PUT /admin/api/upstream-activity/settings", a.withContext(a.requireAdmin(a.withAdminMutation(a.handleAdminUpstreamActivitySettings))))
	mux.HandleFunc("POST /admin/api/keepalive/test", a.withContext(a.requireAdmin(a.withAdminMutation(a.handleAdminKeepaliveTest))))
	mux.HandleFunc("POST /admin/api/upstream/{id}/keepalive-reset", a.withContext(a.requireAdmin(a.withAdminMutation(a.handleAdminUpstreamKeepaliveReset))))
	mux.HandleFunc("GET /admin/api/ua-library", a.withContext(a.requireAdmin(a.handleAdminUALibrary)))
	mux.HandleFunc("POST /admin/api/ua-library", a.withContext(a.requireAdmin(a.withAdminMutation(a.handleAdminUACreate))))
	mux.HandleFunc("PUT /admin/api/ua-library/{id}", a.withContext(a.requireAdmin(a.withAdminMutation(a.handleAdminUAUpdate))))
	mux.HandleFunc("DELETE /admin/api/ua-library/{id}", a.withContext(a.requireAdmin(a.withAdminMutation(a.handleAdminUADelete))))
	mux.HandleFunc("GET /admin/api/upstream", a.withContext(a.requireAdmin(a.handleAdminUpstreamList)))
	mux.HandleFunc("POST /admin/api/upstream", a.withContext(a.requireAdmin(a.withAdminMutation(a.handleAdminUpstreamCreate))))
	mux.HandleFunc("PUT /admin/api/upstream/{id}", a.withContext(a.requireAdmin(a.withAdminMutation(a.handleAdminUpstreamUpdate))))
	mux.HandleFunc("PATCH /admin/api/upstream/{id}/aggregation", a.withContext(a.requireAdmin(a.withAdminMutation(a.handleAdminUpstreamAggregation))))
	mux.HandleFunc("POST /admin/api/upstream/reorder", a.withContext(a.requireAdmin(a.withAdminMutation(a.handleAdminUpstreamReorder))))
	mux.HandleFunc("DELETE /admin/api/upstream/{id}", a.withContext(a.requireAdmin(a.withAdminMutation(a.handleAdminUpstreamDelete))))
	mux.HandleFunc("POST /admin/api/upstream/{id}/reconnect", a.withContext(a.requireAdmin(a.withAdminMutation(a.handleAdminUpstreamReconnect))))
	mux.HandleFunc("GET /admin/api/proxies", a.withContext(a.requireAdmin(a.handleAdminProxiesList)))
	mux.HandleFunc("POST /admin/api/proxies", a.withContext(a.requireAdmin(a.withAdminMutation(a.handleAdminProxiesCreate))))
	mux.HandleFunc("POST /admin/api/proxies/test", a.withContext(a.requireAdmin(a.handleAdminProxyTest)))
	mux.HandleFunc("DELETE /admin/api/proxies/{id}", a.withContext(a.requireAdmin(a.withAdminMutation(a.handleAdminProxiesDelete))))
	mux.HandleFunc("GET /admin/api/settings", a.withContext(a.requireAdmin(a.handleAdminSettings)))
	mux.HandleFunc("PUT /admin/api/settings", a.withContext(a.requireAdmin(a.withAdminMutation(a.handleAdminSettingsUpdate))))
	mux.HandleFunc("GET /admin/api/logs", a.withContext(a.requireAdmin(a.handleAdminLogs)))
	mux.HandleFunc("GET "+adminLogsStreamPath, a.withContext(a.requireAdmin(a.handleAdminLogsStream)))
	mux.HandleFunc("GET /admin/api/logs/download", a.withContext(a.requireAdmin(a.handleAdminLogsDownload)))
	mux.HandleFunc("DELETE /admin/api/logs", a.withContext(a.requireAdmin(a.withAdminMutation(a.handleAdminLogsClear))))
	mux.HandleFunc("GET /admin/api/users", a.withContext(a.requireAdmin(a.handleAdminUsersList)))
	mux.HandleFunc("POST /admin/api/users", a.withContext(a.requireAdmin(a.withAdminMutation(a.handleAdminUsersCreate))))
	mux.HandleFunc("PUT /admin/api/users/{id}", a.withContext(a.requireAdmin(a.withAdminMutation(a.handleAdminUsersUpdate))))
	mux.HandleFunc("DELETE /admin/api/users/{id}", a.withContext(a.requireAdmin(a.withAdminMutation(a.handleAdminUsersDelete))))
	mux.HandleFunc("GET /admin/api/upstream/{id}/libraries", a.withContext(a.requireAdmin(a.handleAdminUpstreamLibraries)))
	mux.HandleFunc("GET /admin/api/home-libraries", a.withContext(a.requireAdmin(a.handleAdminHomeLibrariesGet)))
	mux.HandleFunc("PUT /admin/api/home-libraries", a.withContext(a.requireAdmin(a.withAdminMutation(a.handleAdminHomeLibrariesPut))))
	// The panel answers on /admin/, the URL every install script, the CLI and the
	// README print. "GET /admin/{$}" is the exact-path pattern: without it the
	// "/admin/" subtree below would answer the directory with a file listing.
	mux.HandleFunc("GET /admin/{$}", a.handleAdminPanel)
	mux.Handle("/admin/", a.adminFileServer())
	mux.HandleFunc("GET /admin", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin/", http.StatusFound)
	})
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("GET /{$}", a.handleRoot)
	mux.HandleFunc("/", a.withContext(a.requireAuth(a.handleFallbackProxy)))

	return a.bodyLimitMiddleware(a.loggingMiddleware(a.prefixCompatMiddleware(a.corsMiddleware(a.gzipResponseMiddleware(mux)))))
}
