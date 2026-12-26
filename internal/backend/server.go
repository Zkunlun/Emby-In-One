package backend

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

// App is the main application struct holding all shared dependencies.
type App struct {
	Version            string
	ConfigStore        *ConfigStore
	Logger             *Logger
	IDStore            *IDStore
	Identity           *ClientIdentityService
	Auth               *AuthManager
	Upstream           *UpstreamPool
	UserStore          *UserStore
	WatchStore         *WatchStore
	HiddenLibraries    *HiddenLibraryStore
	ActivityStore      *UpstreamActivityStore
	UALibrary          *UALibrary
	clientPreferences  *clientPreferencesStore
	libraryCache       *upstreamLibraryCache
	sourceProbeCache   detailProbeCache
	PlaybackLimiter    *PlaybackLimiter
	playbackRoutes     *playbackRouteStore
	watchPlayback      playbackWatchCache
	loginLimiter       loginRateLimiter
	noticeThrottle     noticeThrottle
	imageFlight        imageFlightGroup
	keepaliveVerify    keepaliveVerifier
	keepaliveScheduler keepaliveSchedulerState
	resumeNowFn        func() time.Time
	resumeCleanupCh    chan struct{}
	maintenanceMu      sync.Mutex
	maintenanceClosed  bool
	maintenanceCancel  context.CancelFunc
	maintenanceWg      sync.WaitGroup
	// adminMutationMu precedes grantCapacityMu and all other admin write locks.
	adminMutationMu sync.Mutex
	// grantCapacityMu serializes full-config admin writes with authorization-grant
	// mutations so a stale Config snapshot cannot restore an old maxConcurrent or
	// recreate a grant for an upstream that was just deleted.
	grantCapacityMu sync.Mutex
	// watchLifecycleMu coordinates request-scoped authorization/state reads with
	// binding and deletion publication. Never hold it during upstream I/O.
	watchLifecycleMu sync.RWMutex
	lifecyclePending bool // Protected by watchLifecycleMu; unresolved cleanup denies regular access.
}

func NewApp() (*App, error) {
	configStore, err := LoadConfigStore()
	if err != nil {
		return nil, err
	}
	cfg := configStore.Snapshot()
	logger := NewLogger(LogConfig{DataDir: cfg.DataDir})
	logTimeoutNotice(logger, cfg.Timeouts)
	upstreamIDs := make([]string, len(cfg.Upstream))
	for i, source := range cfg.Upstream {
		upstreamIDs[i] = source.ID
	}
	idStore, err := NewIDStore(cfg.DataDir, logger, upstreamIDs...)
	if err != nil {
		_ = logger.Close()
		return nil, err
	}
	success := false
	defer func() {
		if !success {
			_ = idStore.Close()
			_ = logger.Close()
		}
	}()
	var users *UserStore
	var watch *WatchStore
	var hidden *HiddenLibraryStore
	var activity *UpstreamActivityStore
	var prefs *clientPreferencesStore
	if db := idStore.DB(); db != nil {
		users, err = NewUserStore(db, logger)
		if err != nil {
			return nil, err
		}
		watch, err = NewWatchStore(db, logger)
		if err != nil {
			return nil, err
		}
		hidden, err = NewHiddenLibraryStore(db, logger)
		if err != nil {
			return nil, err
		}
		activity, err = newUpstreamActivityStore(db)
		if err != nil {
			return nil, err
		}
		prefs, err = newClientPreferencesStore(db)
		if err != nil {
			return nil, err
		}
	}
	uaLibrary, err := newUALibrary(idStore.DB())
	if err != nil {
		return nil, err
	}
	identity := NewClientIdentityServiceFromDetectedConfig()
	auth, err := NewAuthManager(configStore, identity, logger, users)
	if err != nil {
		return nil, err
	}
	app := &App{ConfigStore: configStore, Logger: logger, IDStore: idStore,
		Identity: identity, Auth: auth, UserStore: users, WatchStore: watch,
		HiddenLibraries: hidden, ActivityStore: activity, UALibrary: uaLibrary, clientPreferences: prefs, libraryCache: newUpstreamLibraryCache(),
		PlaybackLimiter: NewPlaybackLimiter(), playbackRoutes: newPlaybackRouteStore(),
		resumeCleanupCh: make(chan struct{}, 1)}
	app.watchLifecycleMu.Lock()
	app.publishConfiguredSourcesLocked(configStore.Snapshot())
	if idStore.DB() != nil {
		err = app.recoverWatchLifecycleLocked()
	}
	app.watchLifecycleMu.Unlock()
	if err != nil {
		return nil, err
	}
	// Recovery precedes identity migration, upstream login and HTTP authentication.
	if err := identity.migrateSourceOwnership(configStore.Snapshot().Upstream); err != nil {
		return nil, err
	}
	app.installIdentityLifecycle()
	app.Upstream = NewUpstreamPool(configStore.Snapshot(), logger, uaLibrary)
	app.Upstream.SetRetryAuthorizer(func(reqCtx *RequestContext, serverID string) bool {
		if reqCtx == nil || reqCtx.ProxyUser == nil {
			return true
		}
		app.watchLifecycleMu.RLock()
		defer app.watchLifecycleMu.RUnlock()
		if reqCtx.ProxyUser.Role == "admin" {
			return app.Auth == nil || reqCtx.ProxyToken == "" || app.Auth.ValidateToken(reqCtx.ProxyToken) != nil
		}
		return app.requestAuthorizationValidLocked(reqCtx) && app.mediaAccessScopeLocked(reqCtx).allows(serverID)
	})
	app.Upstream.LoginAll()
	success = true
	return app, nil
}

func (a *App) withAdminMutation(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a.adminMutationMu.Lock()
		defer a.adminMutationMu.Unlock()
		if !a.currentRequestAuthorized(requestContextFrom(r.Context())) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"message": "Authentication required"})
			return
		}
		next(w, r)
	}
}

// logTimeoutNotice warns when the per-operation timeouts are tighter than the API
// timeout. Those settings used to be ignored, so after an upgrade an upstream that
// logs in slowly can start failing with nothing else looking wrong.
func logTimeoutNotice(logger *Logger, timeouts TimeoutsConfig) {
	if logger == nil || (timeouts.Login >= timeouts.API && timeouts.HealthCheck >= timeouts.API) {
		return
	}
	logger.Infof("Timeouts are now enforced: login=%dms, healthCheck=%dms, api=%dms; "+
		"raise timeouts.login/healthCheck in the admin panel if an upstream connects slowly",
		timeouts.Login, timeouts.HealthCheck, timeouts.API)
}

func (a *App) Close() error {
	a.maintenanceMu.Lock()
	a.maintenanceClosed = true
	cancel := a.maintenanceCancel
	a.maintenanceCancel = nil
	a.maintenanceMu.Unlock()
	if cancel != nil {
		cancel()
	}
	a.maintenanceWg.Wait()
	if a.Upstream != nil {
		a.Upstream.stopHealthChecks()
	}
	a.stopKeepaliveWorkers()
	if a.IDStore != nil {
		_ = a.IDStore.Close()
	}
	if a.Logger != nil {
		_ = a.Logger.Close()
	}
	return nil
}

func (a *App) Run() error {
	cfg := a.ConfigStore.Snapshot()
	server := &http.Server{
		Addr:              ":" + intToString(cfg.Server.Port),
		Handler:           a.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		// bodyLimitMiddleware caps a request body at 2 MB but not the time it may take to
		// arrive, and an idle connection used to be held forever. WriteTimeout stays unset
		// on purpose: the streaming endpoints write for as long as playback lasts.
		ReadTimeout: 60 * time.Second,
		IdleTimeout: 120 * time.Second,
	}

	// Start periodic stream URL eviction
	evictCtx, evictCancel := context.WithCancel(context.Background())
	a.maintenanceMu.Lock()
	if a.maintenanceClosed {
		a.maintenanceMu.Unlock()
		evictCancel()
		return nil
	}
	a.maintenanceCancel = evictCancel
	a.maintenanceWg.Add(1)
	a.maintenanceMu.Unlock()
	// LIFO defer order ensures cancel runs before Wait.
	defer a.maintenanceWg.Wait()
	defer func() {
		a.maintenanceMu.Lock()
		a.maintenanceCancel = nil
		a.maintenanceMu.Unlock()
		evictCancel()
	}()
	go func() {
		defer a.maintenanceWg.Done()
		maintenanceTicker := time.NewTicker(30 * time.Minute)
		defer maintenanceTicker.Stop()
		leaseTicker := time.NewTicker(time.Minute)
		defer leaseTicker.Stop()
		for {
			select {
			case <-evictCtx.Done():
				return
			case <-maintenanceTicker.C:
				a.IDStore.evictExpiredStreamState()
				a.loginLimiter.cleanup()
				a.cleanupExpiredResumeRecords(evictCtx)
			case <-a.resumeCleanupCh:
				a.cleanupExpiredResumeRecords(evictCtx)
			case <-leaseTicker.C:
				a.settleExpiredPlaybackLeases()
			}
		}
	}()
	a.startKeepaliveScheduler(evictCtx)

	// Graceful shutdown on SIGINT/SIGTERM
	shutdownCh := make(chan os.Signal, 1)
	signal.Notify(shutdownCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(shutdownCh)
	go func() {
		<-shutdownCh
		a.Logger.Infof("Shutdown signal received, draining connections...")
		evictCancel()
		a.Upstream.stopHealthChecks()
		a.stopKeepaliveWorkers()
		if a.Logger != nil {
			a.Logger.CloseSubscribers()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
	}()

	a.Logger.Infof("Go Emby-in-One listening on port %d", cfg.Server.Port)
	err := server.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

const (
	resumeCleanupBatchSize           = 200
	resumeCleanupMaxBatchesPerUser   = 10
	resumeCleanupBatchPause          = 10 * time.Millisecond
	resumeCleanupCheckpointThreshold = 500
)

func (a *App) resumeRetentionNow() time.Time {
	if a != nil && a.resumeNowFn != nil {
		return a.resumeNowFn()
	}
	return time.Now()
}

func resumeRetentionCutoffMs(days int, now time.Time) int64 {
	if days <= 0 {
		return 0
	}
	cutoff := now.UnixMilli() - int64(days)*86_400_000
	if cutoff <= 0 {
		return 1
	}
	return cutoff
}

func (a *App) triggerResumeRetentionCleanup() {
	if a == nil || a.resumeCleanupCh == nil {
		return
	}
	select {
	case a.resumeCleanupCh <- struct{}{}:
	default:
	}
}

func (a *App) cleanupExpiredResumeRecords(ctx context.Context) {
	if a == nil || a.UserStore == nil || a.WatchStore == nil {
		return
	}
	users := a.UserStore.List()
	targetIDs := make([]string, 0, len(users))
	for _, user := range users {
		if user.ResumeRetentionDays > 0 {
			targetIDs = append(targetIDs, user.ID)
		}
	}
	if len(targetIDs) == 0 {
		return
	}

	totalDeleted := 0
	totalCleared := 0

userLoop:
	for _, userID := range targetIDs {
		fallbackCovered := false
		for batch := 0; batch < resumeCleanupMaxBatchesPerUser; batch++ {
			if ctx != nil && ctx.Err() != nil {
				break userLoop
			}
			a.watchLifecycleMu.RLock()
			if a.lifecyclePending {
				a.watchLifecycleMu.RUnlock()
				break userLoop
			}
			current := a.UserStore.Get(userID)
			if current == nil || current.ResumeRetentionDays <= 0 {
				a.watchLifecycleMu.RUnlock()
				fallbackCovered = true
				break
			}
			now := a.resumeRetentionNow()
			cutoffMs := resumeRetentionCutoffMs(current.ResumeRetentionDays, now)
			if cutoffMs <= 0 {
				a.watchLifecycleMu.RUnlock()
				fallbackCovered = true
				break
			}
			deleted, cleared, err := a.WatchStore.CleanupExpiredResumeBatch(userID, cutoffMs, now.UnixMilli(), resumeCleanupBatchSize)
			a.watchLifecycleMu.RUnlock()
			if err != nil {
				if a.Logger != nil {
					a.Logger.Warnf("Resume retention cleanup failed for user %s: %s", userID, redactURLInError(err))
				}
				fallbackCovered = true
				break
			}
			totalDeleted += deleted
			totalCleared += cleared
			if deleted+cleared < resumeCleanupBatchSize {
				fallbackCovered = true
				break
			}
			if batch+1 < resumeCleanupMaxBatchesPerUser {
				timer := time.NewTimer(resumeCleanupBatchPause)
				if ctx != nil {
					select {
					case <-ctx.Done():
						if !timer.Stop() {
							select {
							case <-timer.C:
							default:
							}
						}
						break userLoop
					case <-timer.C:
					}
				} else {
					<-timer.C
				}
			}
		}
		if !fallbackCovered && (ctx == nil || ctx.Err() == nil) {
			a.watchLifecycleMu.RLock()
			if a.lifecyclePending {
				a.watchLifecycleMu.RUnlock()
				break userLoop
			}
			current := a.UserStore.Get(userID)
			if current != nil && current.ResumeRetentionDays > 0 {
				now := a.resumeRetentionNow()
				cutoffMs := resumeRetentionCutoffMs(current.ResumeRetentionDays, now)
				if cutoffMs > 0 {
					deleted, cleared, err := a.WatchStore.CleanupExpiredResumeFallbackBatch(userID, cutoffMs, resumeCleanupBatchSize)
					if err != nil {
						if a.Logger != nil {
							a.Logger.Warnf("Resume retention fallback cleanup failed for user %s: %s", userID, redactURLInError(err))
						}
					} else {
						totalDeleted += deleted
						totalCleared += cleared
					}
				}
			}
			a.watchLifecycleMu.RUnlock()
		}
	}

	if ctx != nil && ctx.Err() != nil {
		return
	}
	if totalDeleted+totalCleared >= resumeCleanupCheckpointThreshold {
		if err := a.WatchStore.CheckpointWALPassive(); err != nil && a.Logger != nil {
			a.Logger.Warnf("Resume retention WAL checkpoint failed: %s", redactURLInError(err))
		}
	}
	if totalDeleted+totalCleared > 0 && a.Logger != nil {
		a.Logger.Infof("Resume retention cleanup finished: deleted=%d cleared=%d", totalDeleted, totalCleared)
	}
}
