package server

import (
	"cmp"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/handlers"
	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/acl"
	"github.com/maxiofs/maxiofs/internal/api"
	"github.com/maxiofs/maxiofs/internal/audit"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/bgwork"
	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/maxiofs/maxiofs/internal/config"
	"github.com/maxiofs/maxiofs/internal/encsecret"
	idpkg "github.com/maxiofs/maxiofs/internal/idp"
	_ "github.com/maxiofs/maxiofs/internal/idp/ldap"  // Register LDAP provider
	_ "github.com/maxiofs/maxiofs/internal/idp/oauth" // Register OAuth provider
	"github.com/maxiofs/maxiofs/internal/inventory"
	"github.com/maxiofs/maxiofs/internal/kek"
	"github.com/maxiofs/maxiofs/internal/lifecycle"
	"github.com/maxiofs/maxiofs/internal/logging"
	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/maxiofs/maxiofs/internal/metrics"
	"github.com/maxiofs/maxiofs/internal/middleware"
	"github.com/maxiofs/maxiofs/internal/notifications"
	"github.com/maxiofs/maxiofs/internal/object"
	"github.com/maxiofs/maxiofs/internal/replication"
	"github.com/maxiofs/maxiofs/internal/settings"
	"github.com/maxiofs/maxiofs/internal/share"
	"github.com/maxiofs/maxiofs/internal/storage"
	"github.com/maxiofs/maxiofs/pkg/s3compat"
	"github.com/sirupsen/logrus"
)

// Server represents the MaxIOFS server
type Server struct {
	config        *config.Config
	httpServer    *http.Server
	consoleServer *http.Server
	apiHandler    *api.Handler
	// consoleScriptHash is the CSP source of the one inline script the
	// console's page has.
	consoleScriptHash string
	clusterServer     *http.Server // dedicated inter-node communication port
	clusterServerMu   sync.Mutex
	storageBackend    storage.Backend
	metadataStore     metadata.Store
	bucketManager     bucket.Manager
	objectManager     object.Manager
	authManager       auth.Manager
	db                *sql.DB
	auditManager      *audit.Manager
	metricsManager    metrics.Manager
	// taskObserver is told of each run of a background task.
	taskObserver        bgwork.TaskObserver
	settingsManager     *settings.Manager
	kekStore            *kek.Store // DB-backed encryption KEK (envelope encryption)
	encSecret           *encsecret.Store
	encSecretSync       *cluster.EncryptionSecretSync
	loggingManager      *logging.Manager
	shareManager        share.Manager
	replicationManager  *replication.Manager
	clusterManager      *cluster.Manager
	bucketStateReceiver *cluster.BucketStateReceiver
	rowStates           *cluster.RowStates
	apiRateLimiter      *auth.APIRateLimiter // per-user S3 API rate limiter
	tenantSyncMgr       *cluster.TenantSyncManager
	userSyncMgr         *cluster.UserSyncManager
	accessKeySyncMgr    *cluster.AccessKeySyncManager
	stsSessionSyncMgr   *cluster.STSSessionSyncManager
	consoleSessionSync  *cluster.ConsoleSessionSyncManager
	sessionRenewals     sessionRenewals
	iamSyncMgr          *cluster.IAMSyncManager
	settingsSyncMgr     *cluster.SettingsSyncManager
	leaderMgr           *cluster.LeaderManager
	// clusterJobs tells whether this node runs the jobs that act on the whole
	// cluster: always outside a cluster, the coordinator only inside one.
	clusterJobs func() bool
	// joinCode is the code this node, in no cluster, opened to be added to one.
	joinCode joinCode
	// consoleRouter is kept so a configuration write forwarded by another node
	// can be replayed through the same routes a direct request would take.
	consoleRouter           *mux.Router
	bucketPermissionSyncMgr *cluster.BucketPermissionSyncManager
	idpProviderSyncMgr      *cluster.IDPProviderSyncManager
	groupMappingSyncMgr     *cluster.GroupMappingSyncManager
	groupSyncMgr            *cluster.GroupSyncManager
	deletionLogSyncMgr      *cluster.DeletionLogSyncManager
	globalConfigSyncMgr     *cluster.GlobalConfigSyncManager
	haSyncWorker            *cluster.HASyncWorker
	antiEntropyScrubber     *cluster.AntiEntropyScrubber
	deadNodeReconciler      *cluster.DeadNodeReconciler
	reg                     *registry
	notificationHub         *NotificationHub
	quotaAlerts             *alertLevels
	bucketQuotaAlerts       *alertLevels
	systemMetrics           *metrics.SystemMetricsTracker
	lifecycleWorker         *lifecycle.Worker
	inventoryManager        *inventory.Manager
	inventoryWorker         *inventory.Worker
	accessLogger            *BucketAccessLogger
	idpManager              *idpkg.Manager
	startTime               time.Time       // Server start time for uptime calculation
	version                 string          // Server version
	commit                  string          // Git commit hash
	buildDate               string          // Build date
	serverCtx               context.Context // lifecycle context, set in Start()
	shuttingDown            atomic.Bool
	encWorkerRunning        atomic.Bool // single-flight guard for the encryption worker pass
	encWorkers              workerGroup
	workers                 workerGroup // background workers that write to the stores
	clusterBgOnce           sync.Once   // ensures cluster background services start exactly once
	oauthCodeStore          sync.Map    // one-time OAuth exchange codes, keyed by random hex, TTL 60s
}

var errServerShuttingDown = errors.New("server is shutting down")

// backgroundContext is the server's lifetime, for work a request starts and
// does not wait for.
func (s *Server) backgroundContext() context.Context {
	if s.serverCtx != nil {
		return s.serverCtx
	}
	return context.Background()
}

// workerGroup runs background goroutines. Once closed it starts no more, so
// shutdown can wait for the running ones.
type workerGroup struct {
	mu     sync.Mutex
	closed bool
	stop   context.CancelFunc // called on close
	wg     sync.WaitGroup
}

// start runs fn unless the group is closed, and reports whether it did. kind
// names the group in the log.
func (g *workerGroup) start(kind, name string, fn func()) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		logrus.WithField("worker", name).Debug("Rejected " + kind + " worker after shutdown started")
		return false
	}
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		fn()
	}()
	return true
}

// setStop keeps cancel to be called on close. It is false, and keeps nothing,
// when the group is closed or already has one.
func (g *workerGroup) setStop(cancel context.CancelFunc) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed || g.stop != nil {
		return false
	}
	g.stop = cancel
	return true
}

// close starts no more workers and calls the stop kept.
func (g *workerGroup) close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closed = true
	if g.stop != nil {
		g.stop()
	}
}

// goWorker runs a background worker and records it. Shutdown waits for every
// worker to return before closing the stores: Pebble panics on use after close,
// so a worker still writing while the store shuts down takes the process down
// with it.
func (s *Server) goWorker(name string, fn func()) bool {
	return s.workers.start("background", name, fn)
}

func (s *Server) goEncryptionWorker(name string, fn func()) bool {
	return s.encWorkers.start("encryption", name, fn)
}

func (s *Server) stopEncryptionWorkers() {
	s.encWorkers.close()
	s.encWorkers.wg.Wait()
}

func (s *Server) componentRegistry() *registry {
	if s.reg == nil {
		s.reg = &registry{}
	}
	return s.reg
}

// New creates a new MaxIOFS server
func New(cfg *config.Config) (*Server, error) {
	metadataStore, storageBackend, err := openStorage(cfg)
	if err != nil {
		return nil, err
	}

	// Initialize managers
	bucketManager := bucket.NewManager(storageBackend, metadataStore)

	// Auth manager first: it owns the SQLite DB, which the KEK bootstrap
	// (below) needs before the object manager can be created.
	authManager := auth.NewManager(cfg.Auth, cfg.DataDir)
	db, kekStore, encSecret, err := openSecrets(cfg, authManager)
	if err != nil {
		return nil, err
	}

	objectManager := object.NewManager(storageBackend, metadataStore, cfg.Storage, object.WithKEKProvider(kekStore), object.WithDataDir(cfg.DataDir))
	settingsManager, loggingManager, auditManager, err := openSettings(cfg, db, authManager, bucketManager)
	if err != nil {
		return nil, err
	}
	connectObjectManager(objectManager, bucketManager, authManager)

	reg := &registry{}

	// Stopped last: its quota-alert reads must finish before the store closes.
	if c, ok := bucketManager.(component); ok {
		supervise(reg, "bucketManager", c)
	}

	metricsManager := supervise(reg, "metrics", metrics.NewManagerWithStore(cfg.Metrics, cfg.DataDir, metadataStore))

	// Initialize system metrics
	systemMetrics := metrics.NewSystemMetrics(cfg.Storage.Root)

	wireMetrics(metricsManager, systemMetrics, settingsManager, metadataStore, storageBackend, objectManager, bucketManager, authManager)
	taskObserver := bgwork.TaskObserver(func(task string, elapsed time.Duration, failed bool) {
		metricsManager.RecordBackgroundTask(task, elapsed, !failed)
	})

	// Initialize share manager with same database as auth
	shareManager, err := share.NewManagerWithDB(cfg.DataDir, encSecret.Current)
	if err != nil {
		return nil, fmt.Errorf("failed to create share manager: %w", err)
	}

	// Initialize SSE notification hub
	notificationHub := NewNotificationHub()
	notificationHub.SetEventObserver(metricsManager.RecordSystemEvent)

	// Initialize quota alert trackers
	quotaAlerts := &alertLevels{}
	bucketQuotaAlerts := &alertLevels{}

	// Initialize lifecycle worker
	lifecycleWorker := supervise(reg, "lifecycle", lifecycle.NewWorker(bucketManager, objectManager, metadataStore))
	lifecycleWorker.SetDefaultAbortIncompleteDays(abortIncompleteDays(settingsManager))

	// Initialize inventory manager and worker
	inventoryManager := inventory.NewManager(db)
	inventoryWorker := supervise(reg, "inventory", inventory.NewWorker(inventoryManager, bucketManager, metadataStore, objectManager))

	// Initialize IDP manager
	idpStore := idpkg.NewStore(db)
	idpManager := idpkg.NewManager(idpStore, encSecret.Current)
	encSecret.SetReencrypters(share.Reencrypt, replication.ReencryptCredentials, idpkg.ReencryptSecrets, idpkg.ReencryptSessionTokens)
	reportUnreadableCredentials(encSecret)

	replicationManager, err := newReplicationManager(cfg, db, encSecret, objectManager)
	if err != nil {
		return nil, err
	}

	// Initialize cluster schema (uses same SQLite DB as auth and replication)
	if err := initClusterSchemas(db); err != nil {
		return nil, err
	}

	clusterManager := cluster.NewManager(db)
	observeTasks(taskObserver, lifecycleWorker, inventoryWorker, replicationManager, clusterManager, auditManager)

	// Get local node ID from cluster config (if cluster is initialized)
	supervise(reg, "replication", replicationManager)

	// Initialize tenant synchronization manager
	tenantSyncMgr := supervise(reg, "tenantSync", cluster.NewTenantSyncManager(db, clusterManager))

	// Initialize user synchronization manager
	userSyncMgr := supervise(reg, "userSync", cluster.NewUserSyncManager(db, clusterManager))

	// Initialize access key synchronization manager
	accessKeySyncMgr := supervise(reg, "accessKeySync", cluster.NewAccessKeySyncManager(db, clusterManager))

	// Initialize STS session synchronization manager
	stsSessionSyncMgr := supervise(reg, "stsSessionSync", cluster.NewSTSSessionSyncManager(db, clusterManager))
	consoleSessionSync := supervise(reg, "consoleSessionSync", cluster.NewConsoleSessionSyncManager(db, clusterManager))
	iamSyncMgr := supervise(reg, "iamSync", cluster.NewIAMSyncManager(db, clusterManager))
	settingsSyncMgr := supervise(reg, "settingsSync", cluster.NewSettingsSyncManager(db, clusterManager))
	leaderMgr := supervise(reg, "leader", cluster.NewLeaderManager(db, clusterManager))
	encSecretSync := supervise(reg, "encryptionSecretSync", cluster.NewEncryptionSecretSync(clusterManager, leaderMgr, encSecret))

	// Initialize bucket permission synchronization manager
	bucketPermissionSyncMgr := supervise(reg, "bucketPermissionSync", cluster.NewBucketPermissionSyncManager(db, clusterManager))

	// Initialize IDP provider synchronization manager
	idpProviderSyncMgr := supervise(reg, "idpProviderSync", cluster.NewIDPProviderSyncManager(db, clusterManager))

	// Initialize group mapping synchronization manager
	groupMappingSyncMgr := supervise(reg, "groupMappingSync", cluster.NewGroupMappingSyncManager(db, clusterManager))

	// Initialize internal group synchronization manager (groups + group_members)
	groupSyncMgr := supervise(reg, "groupSync", cluster.NewGroupSyncManager(db, clusterManager))

	// What a row refers to is sent before it: a peer refuses the row without it.
	userSyncMgr.Before = tenantSyncMgr.SyncNow
	idpProviderSyncMgr.Before = tenantSyncMgr.SyncNow
	accessKeySyncMgr.Before = userSyncMgr.SyncNow
	groupSyncMgr.Before = userSyncMgr.SyncNow
	bucketPermissionSyncMgr.Before = groupSyncMgr.SyncNow
	groupMappingSyncMgr.Before = idpProviderSyncMgr.SyncNow

	// Initialize deletion log synchronization manager
	deletionLogSyncMgr := supervise(reg, "deletionLogSync", cluster.NewDeletionLogSyncManager(db, clusterManager))

	// Initialize global config and node list synchronization manager
	globalConfigSyncMgr := supervise(reg, "globalConfigSync", cluster.NewGlobalConfigSyncManager(db, clusterManager))
	// Cluster-shared encryption KEKs ride the same periodic sync (covers
	// nodes that were offline during a KEK rotation).
	globalConfigSyncMgr.SetKEKProvider(kekStore)

	setLocalNode(objectManager, clusterManager)

	// The HA layer decides on every write whether the cluster replicates it, so
	// a cluster created or joined while running replicates without a restart.
	objectManager = cluster.NewHAObjectManager(objectManager, clusterManager)

	aclMgr, _ := bucketManager.GetACLManager().(acl.Manager)

	// Every node of a cluster holds every bucket: its changes, and those of
	// the rows it keeps in this database, are sent to the other nodes. One node, the coordinator, runs the jobs that act on
	// every bucket: it expires objects through the manager that sends its
	// deletes, writes the inventory reports and runs the scheduled
	// replication rules.
	bucketStates := cluster.NewBucketStates(clusterManager, metadataStore, aclMgr)
	bucketStateReceiver := cluster.NewBucketStateReceiver(metadataStore, storageBackend, aclMgr, bucketManager,
		objectManager, metadataStore, db, objectManager, bucketStates.Publish)
	rowStates := cluster.NewRowStates(clusterManager)
	bucketStates.SetRowStates(rowStates)
	inventoryManager.SetChangeObserver(rowStates.Changed)
	replicationManager.SetChangeObserver(rowStates.Changed)
	shareManager.SetChangeObserver(rowStates.Changed)
	clusterJobs := runsClusterJobsHere(clusterManager, leaderMgr)
	lifecycleWorker.SetObjectManager(objectManager)
	inventoryWorker.SetObjectManager(objectManager)
	lifecycleWorker.SetExpirationGate(clusterJobs)
	inventoryWorker.SetRunGate(clusterJobs)
	replicationManager.SetScheduleGate(clusterJobs)

	// Initialize HA initial-sync worker
	haSyncWorker := supervise(reg, "haSync", cluster.NewHASyncWorker(objectManager, bucketManager, clusterManager, metadataStore))
	haSyncWorker.SetBucketStates(bucketStates)

	// Initialize anti-entropy scrubber (PebbleStore implements RawKVStore for crash-safe checkpoints).
	antiEntropyScrubber := supervise(reg, "antiEntropy", cluster.NewAntiEntropyScrubber(objectManager, bucketManager, clusterManager, metadataStore))
	antiEntropyScrubber.SetBucketStates(bucketStates)
	clusterManager.OnReplicaBack(antiEntropyScrubber.CatchUp)
	// The copies a removed node held, and those of every write once a day,
	// are repaired.
	clusterManager.OnNodeRemoved(func(string) { haSyncWorker.StartRepair(context.Background()) })
	clusterManager.OnLeft(dropEntriesHeldElsewhere(haSyncWorker))
	antiEntropyScrubber.AfterCycle(func() { haSyncWorker.StartRepair(context.Background()) })
	antiEntropyScrubber.SetPlaceWrites(haSyncWorker.PlaceWrites)

	// Dead-node reconciler is wired below after the Server struct is built so
	// it can capture the notification hub for SSE emission.
	var deadNodeReconciler *cluster.DeadNodeReconciler

	httpServer, consoleServer, clusterServer := newHTTPServers(cfg, notificationHub)

	apiRateLimiter := supervise(reg, "apiRateLimiter", auth.NewAPIRateLimiter())

	server := &Server{
		config:                  cfg,
		httpServer:              httpServer,
		consoleServer:           consoleServer,
		storageBackend:          storageBackend,
		metadataStore:           metadataStore,
		bucketManager:           cluster.NewHABucketManager(bucketManager, bucketStates),
		objectManager:           objectManager,
		authManager:             authManager,
		db:                      db,
		auditManager:            auditManager,
		metricsManager:          metricsManager,
		taskObserver:            taskObserver,
		settingsManager:         settingsManager,
		kekStore:                kekStore,
		encSecret:               encSecret,
		encSecretSync:           encSecretSync,
		loggingManager:          loggingManager,
		shareManager:            shareManager,
		replicationManager:      replicationManager,
		clusterManager:          clusterManager,
		clusterServer:           clusterServer,
		bucketStateReceiver:     bucketStateReceiver,
		rowStates:               rowStates,
		haSyncWorker:            haSyncWorker,
		antiEntropyScrubber:     antiEntropyScrubber,
		deadNodeReconciler:      deadNodeReconciler,
		reg:                     reg,
		apiRateLimiter:          apiRateLimiter,
		tenantSyncMgr:           tenantSyncMgr,
		userSyncMgr:             userSyncMgr,
		accessKeySyncMgr:        accessKeySyncMgr,
		stsSessionSyncMgr:       stsSessionSyncMgr,
		consoleSessionSync:      consoleSessionSync,
		iamSyncMgr:              iamSyncMgr,
		settingsSyncMgr:         settingsSyncMgr,
		leaderMgr:               leaderMgr,
		clusterJobs:             clusterJobs,
		bucketPermissionSyncMgr: bucketPermissionSyncMgr,
		idpProviderSyncMgr:      idpProviderSyncMgr,
		groupMappingSyncMgr:     groupMappingSyncMgr,
		groupSyncMgr:            groupSyncMgr,
		deletionLogSyncMgr:      deletionLogSyncMgr,
		globalConfigSyncMgr:     globalConfigSyncMgr,
		notificationHub:         notificationHub,
		quotaAlerts:             quotaAlerts,
		bucketQuotaAlerts:       bucketQuotaAlerts,
		systemMetrics:           systemMetrics,
		lifecycleWorker:         lifecycleWorker,
		inventoryManager:        inventoryManager,
		inventoryWorker:         inventoryWorker,
		idpManager:              idpManager,
		startTime:               time.Now(), // Record server start time
	}
	metadataStore.OnBucketWritten(server.keepBucketMarker)

	// Wire the dead-node reconciler now that the Server is built — the
	// emitter closure relays events to SSE clients via the notification hub.
	server.deadNodeReconciler = supervise(server.componentRegistry(), "deadNodeReconciler", cluster.NewDeadNodeReconciler(
		clusterManager,
		haSyncWorker,
		func(ev cluster.DeadNodeEvent) {
			server.broadcastDeadNodeEvent(ev)
		},
	))

	// The degraded state follows the health of the nodes.
	clusterManager.OnHealthChange(func() { server.deadNodeReconciler.RecomputeDegradedState(server.backgroundContext()) })

	clusterManager.SetStoragePressureEmitter(func(ev cluster.StoragePressureEvent) {
		server.broadcastStoragePressureEvent(ev)
	})

	server.wireCallbacks(bucketManager)
	moveConsoleNotifications(metadataStore, server.bucketManager)
	server.dropOrphanedBucketState(context.Background())
	server.bucketManager = &clientBuckets{Manager: server.bucketManager, s: server}

	// Setup routes
	if err := server.setupRoutes(); err != nil {
		return nil, fmt.Errorf("failed to setup routes: %w", err)
	}

	return server, nil
}

// openSecrets seeds the bootstrap access key and opens what the stores are
// encrypted with: the KEK of the objects and the secret of the stored
// credentials, both kept in the database the auth manager owns.
func openSecrets(cfg *config.Config, authManager auth.Manager) (*sql.DB, *kek.Store, *encsecret.Store, error) {
	if err := auth.SeedBootstrapAccessKey(context.Background(), authManager); err != nil {
		return nil, nil, nil, err
	}

	// Initialize settings manager (uses same SQLite DB as auth)
	db, ok := authManager.GetDB().(*sql.DB)
	if !ok {
		return nil, nil, nil, fmt.Errorf("failed to get SQLite database from auth manager")
	}

	// Bootstrap the encryption KEK: DB value → seed from config.yaml → generate.
	// The DB is the source of truth; the config key is only ever a seed.
	kekStore, err := kek.Bootstrap(db, cfg.Storage.EncryptionKey)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to bootstrap encryption KEK: %w", err)
	}

	// The secret identity provider secrets, replication destination keys and
	// share link keys are encrypted with lives in the database as well. The
	// first start stores the one they were encrypted with: auth.encryption_secret,
	// or else an explicit auth.jwt_secret; a generated JWT secret changed every
	// start, so it is not one.
	encSecret, err := encsecret.Bootstrap(db, cfg.Auth.EncryptionSecret, jwtSecretSeed(cfg))
	if err != nil {
		return nil, nil, nil, err
	}
	authManager.(interface{ SetEncryptionSecret(func() string) }).SetEncryptionSecret(encSecret.Current)
	return db, kekStore, encSecret, nil
}

// openSettings opens the settings the console changes, the logging they set
// and the audit log, and gives the settings to the auth manager.
func openSettings(cfg *config.Config, db *sql.DB, authManager auth.Manager, bucketManager bucket.Manager) (*settings.Manager, *logging.Manager, *audit.Manager, error) {
	settingsManager, err := settings.NewManager(db, logrus.StandardLogger())
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to create settings manager: %w", err)
	}

	// Initialize logging manager
	loggingManager := logging.NewManager(logrus.StandardLogger())
	loggingManager.SetSettingsManager(settingsManager)

	// Initialize logging target store (database-backed multiple targets)
	if err := loggingManager.InitTargetStore(db); err != nil {
		logrus.WithError(err).Warn("Failed to initialize logging target store, using legacy settings")
	}

	auditManager, err := openAudit(cfg, settingsManager, authManager, bucketManager)
	if err != nil {
		return nil, nil, nil, err
	}

	// Connect settings manager to auth manager for dynamic rate limiting and session config
	if am, ok := authManager.(interface{ SetSettingsManager(auth.SettingsManager) }); ok {
		am.SetSettingsManager(settingsManager)
	}
	return settingsManager, loggingManager, auditManager, nil
}

// connectObjectManager gives the object manager the bucket manager, for the
// bucket counts, and the auth manager, for the tenant quotas.
func connectObjectManager(objectManager object.Manager, bucketManager bucket.Manager, authManager auth.Manager) {
	if om, ok := objectManager.(interface {
		SetBucketManager(interface {
			IncrementObjectCount(ctx context.Context, tenantID, name string, sizeBytes int64) error
			DecrementObjectCount(ctx context.Context, tenantID, name string, sizeBytes int64) error
			AdjustBucketSize(ctx context.Context, tenantID, name string, sizeDelta int64) error
		})
	}); ok {
		om.SetBucketManager(bucketManager)
	}
	if om, ok := objectManager.(interface {
		SetAuthManager(interface {
			IncrementTenantStorage(ctx context.Context, tenantID string, bytes int64) error
			DecrementTenantStorage(ctx context.Context, tenantID string, bytes int64) error
			CheckTenantStorageQuota(ctx context.Context, tenantID string, additionalBytes int64) error
		})
	}); ok {
		om.SetAuthManager(authManager)
	}
}

// abortIncompleteDays is the storage.abort_incomplete_multipart_days setting,
// 0 when it cannot be read.
func abortIncompleteDays(settingsManager *settings.Manager) func() int {
	return func() int {
		days, err := settingsManager.GetInt("storage.abort_incomplete_multipart_days")
		if err != nil {
			return 0
		}
		return days
	}
}

// newReplicationManager is the replication manager, its destination keys
// encrypted with the stored credentials' secret. Its workers, queue, retries
// and retention are the replication package's defaults.
func newReplicationManager(cfg *config.Config, db *sql.DB, encSecret *encsecret.Store, objectManager object.Manager) (*replication.Manager, error) {
	replicationConfig := replication.ReplicationConfig{
		CredentialEncryptionKey: encSecret.Current, // AES-256-GCM encrypt destination_secret_key at rest
		AllowInternalEndpoints:  cfg.Replication.AllowInternalEndpoints,
	}
	if replicationConfig.AllowInternalEndpoints {
		logrus.Warn("Replication SSRF protection disabled: allow_internal_endpoints is true — private/internal IPs are reachable")
	}
	// Create adapters for replication manager
	objectManagerAdapted := &objectManagerAdapter{mgr: objectManager}
	objectAdapter := replication.NewRealObjectAdapter(objectManagerAdapted)
	bucketLister := &bucketListerAdapter{mgr: objectManager}
	replicationManager, err := replication.NewManager(db, replicationConfig, objectAdapter, objectManagerAdapted, bucketLister)
	if err != nil {
		return nil, fmt.Errorf("failed to create replication manager: %w", err)
	}
	return replicationManager, nil
}

func initClusterSchemas(db *sql.DB) error {
	if err := cluster.InitSchema(db); err != nil {
		return fmt.Errorf("failed to initialize cluster schema: %w", err)
	}
	if err := cluster.InitReplicationSchema(db); err != nil {
		return fmt.Errorf("failed to initialize cluster replication schema: %w", err)
	}
	return nil
}

// observeTasks tells observer of each run of the background tasks.
func observeTasks(observer bgwork.TaskObserver, lifecycleWorker *lifecycle.Worker, inventoryWorker *inventory.Worker,
	replicationManager *replication.Manager, clusterManager *cluster.Manager, auditManager *audit.Manager) {
	lifecycleWorker.SetTaskObserver(observer)
	inventoryWorker.SetTaskObserver(observer)
	replicationManager.SetTaskObserver(observer)
	clusterManager.SetTaskObserver(observer)
	if auditManager != nil {
		auditManager.SetTaskObserver(observer)
	}
}

// setLocalNode tells the object manager, which knows the entries whose data
// this node holds by its ID, the ID of this node in a cluster.
func setLocalNode(objectManager object.Manager, clusterManager *cluster.Manager) {
	setter, ok := objectManager.(object.LocalNodeSetter)
	if !ok {
		return
	}
	setter.SetLocalNode(func() string {
		config, err := clusterManager.GetConfig(context.Background())
		if err != nil || !config.IsClusterEnabled {
			return ""
		}
		return config.NodeID
	})
}

// dropEntriesHeldElsewhere is what a node that leaves the cluster does: it
// keeps only the writes it holds.
func dropEntriesHeldElsewhere(haSyncWorker *cluster.HASyncWorker) func(localID string) {
	return func(localID string) {
		haSyncWorker.Spawn(func() {
			if err := haSyncWorker.DropEntriesHeldElsewhere(context.Background(), localID); err != nil {
				logrus.WithError(err).Warn("Some writes the cluster holds were not dropped from this node")
			}
		})
	}
}

// newHTTPServers are the servers of the S3 API, the console and the cluster,
// the cluster's on port 8082 unless another is set.
func newHTTPServers(cfg *config.Config, notificationHub *NotificationHub) (httpServer, consoleServer, clusterServer *http.Server) {
	httpServer = &http.Server{
		Addr:              cfg.Listen,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	consoleServer = &http.Server{
		Addr:              cfg.ConsoleListen,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	// A notification stream never ends of itself: a shutdown ends them.
	consoleServer.RegisterOnShutdown(notificationHub.CloseStreams)

	clusterListen := cfg.ClusterListen
	if clusterListen == "" {
		clusterListen = ":8082"
	}
	clusterServer = &http.Server{
		Addr:              clusterListen,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	return httpServer, consoleServer, clusterServer
}

// moveConsoleNotifications makes the notifications the console kept apart
// before the bucket's own.
func moveConsoleNotifications(store *metadata.PebbleStore, buckets bucket.Manager) {
	if err := notifications.MoveToBuckets(context.Background(), store, buckets); err != nil {
		logrus.WithError(err).Warn("Notifications set in the console could not all be moved to their buckets")
	}
}

// jwtSecretSeed is the JWT secret the encryption secret may be seeded from:
// one set in the configuration. A generated one changes every start.
func jwtSecretSeed(cfg *config.Config) string {
	if cfg.Auth.JWTSecretAutoGenerated {
		return ""
	}
	return cfg.Auth.JWTSecret
}

// reportUnreadableCredentials logs the stored credentials the encryption
// secret does not decrypt, to be entered again.
func reportUnreadableCredentials(encSecret *encsecret.Store) {
	unreadable, err := encSecret.Check(context.Background())
	switch {
	case err != nil:
		logrus.WithError(err).Error("Could not check the stored credentials against the encryption secret")
	case len(unreadable) > 0:
		logrus.WithField("credentials", unreadable).
			Error("Stored credentials the encryption secret does not decrypt; enter them again")
	}
}

// openStorage opens the metadata store and the storage backend, migrated to
// this release's formats, and finishes what a stop left half done: orphaned
// uploads and pending bucket removals.
func openStorage(cfg *config.Config) (*metadata.PebbleStore, storage.Backend, error) {
	if err := storage.ValidateBackend(cfg.Storage); err != nil {
		return nil, nil, err
	}

	// Migrate Pebble v1 → Pebble v2 if the on-disk format is from an older release
	if err := metadata.MigrateFromPebbleV1IfNeeded(cfg.DataDir, logrus.StandardLogger()); err != nil {
		return nil, nil, fmt.Errorf("pebble v1→v2 migration failed: %w", err)
	}

	// Initialize metadata store (Pebble v2)
	metadataStore, err := metadata.NewPebbleStore(metadata.PebbleOptions{
		DataDir:     cfg.DataDir,
		Logger:      logrus.StandardLogger(),
		CacheSizeMB: cfg.Storage.MetadataCacheSizeMB,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create metadata store: %w", err)
	}

	// The storage layout migration reads the index, so it runs after the store
	// is open and before the backend, which refuses an older layout.
	if err := migrateStorageLayout(cfg, metadataStore); err != nil {
		metadataStore.Close() //nolint:errcheck
		return nil, nil, err
	}

	// Initialize storage backend
	storageBackend, err := storage.NewBackend(cfg.Storage)
	if err != nil {
		metadataStore.Close() //nolint:errcheck
		return nil, nil, fmt.Errorf("failed to create storage backend: %w", err)
	}

	sweepOrphanedUploads(context.Background(), storageBackend, metadataStore)
	finishPendingBucketRemovals(context.Background(), storageBackend, metadataStore)

	return metadataStore, storageBackend, nil
}

// openAudit opens the audit log when it is on, and gives it to what records
// in it: sign-ins and buckets. Nil when it is off.
func openAudit(cfg *config.Config, settingsManager *settings.Manager, authManager auth.Manager, bucketManager bucket.Manager) (*audit.Manager, error) {
	if !cfg.Audit.Enable {
		return nil, nil
	}
	auditStore, err := audit.NewSQLiteStore(cfg.Audit.DBPath, logrus.StandardLogger())
	if err != nil {
		return nil, fmt.Errorf("failed to create audit store: %w", err)
	}
	auditManager := audit.NewManager(auditStore, logrus.StandardLogger())
	auditManager.SetSettingsManager(settingsManager)
	if am, ok := authManager.(interface{ SetAuditManager(*audit.Manager) }); ok {
		am.SetAuditManager(auditManager)
	}
	if bm, ok := bucketManager.(interface{ SetAuditManager(*audit.Manager) }); ok {
		bm.SetAuditManager(auditManager)
	}
	return auditManager, nil
}

// wireMetrics connects what this node measures to the metrics manager: the
// system, the settings that tune it, every bucket's usage, the metadata
// cache, and what storage, objects, buckets and sign-ins record.
func wireMetrics(metricsManager metrics.Manager, systemMetrics *metrics.SystemMetricsTracker, settingsManager *settings.Manager,
	metadataStore *metadata.PebbleStore, storageBackend storage.Backend, objectManager object.Manager, bucketManager bucket.Manager, authManager auth.Manager) {
	// Connect system metrics to metrics manager
	if mm, ok := metricsManager.(interface {
		SetSystemMetrics(*metrics.SystemMetricsTracker)
	}); ok {
		mm.SetSystemMetrics(systemMetrics)
	}

	// Connect settings manager to metrics manager for dynamic configuration (hot-reload)
	if mm, ok := metricsManager.(interface {
		SetSettingsManager(interface {
			GetInt(key string) (int, error)
			GetBool(key string) (bool, error)
		})
	}); ok {
		mm.SetSettingsManager(settingsManager)
	}

	// Initialize global performance collector
	// Keep last 10,000 samples per operation, 1 hour retention
	metrics.InitGlobalPerformanceCollector(10000, 1*time.Hour)

	// What this node holds of every bucket, read at every scrape.
	if mm, ok := metricsManager.(interface {
		SetBucketUsageProvider(metrics.BucketUsageProvider)
	}); ok {
		mm.SetBucketUsageProvider(func() ([]metrics.BucketUsage, error) {
			buckets, err := bucketManager.ListBuckets(context.Background(), "")
			if err != nil {
				return nil, err
			}
			usage := make([]metrics.BucketUsage, 0, len(buckets))
			for _, b := range buckets {
				usage = append(usage, metrics.BucketUsage{Name: b.Name, Objects: b.ObjectCount, Bytes: b.TotalSize})
			}
			return usage, nil
		})
	}
	if mm, ok := metricsManager.(interface {
		SetCacheStatsProvider(metrics.CacheStatsProvider)
	}); ok {
		mm.SetCacheStatsProvider(metadataStore.CacheStats)
	}
	if fs, ok := storageBackend.(interface {
		SetOperationObserver(storage.OperationObserver)
	}); ok {
		fs.SetOperationObserver(metricsManager.RecordStorageOperation)
	}
	if om, ok := objectManager.(interface {
		SetMetricsRecorder(object.MetricsRecorder)
	}); ok {
		om.SetMetricsRecorder(metricsManager)
	}
	if bm, ok := bucketManager.(interface {
		SetMetricsRecorder(bucket.BucketMetricsRecorder)
	}); ok {
		bm.SetMetricsRecorder(metricsManager)
	}
	if am, ok := authManager.(interface {
		SetAuthObserver(func(method string, success bool, reason string))
	}); ok {
		am.SetAuthObserver(metricsManager.RecordAuthAttempt)
	}
}

// wireCallbacks connects what the managers report to what the server does
// with it: a user changed or locked, a session, a new coordinator, a quota
// crossed, a bucket owned or removed. buckets is the bucket manager itself,
// not the cluster's wrapper over it, which takes no callbacks.
func (s *Server) wireCallbacks(buckets bucket.Manager) {
	// Connect user locked callback to send SSE notifications
	logrus.Info("Setting up user locked callback for SSE notifications")
	// A change of a user is sent to the other nodes at once, in the background.
	s.authManager.SetUsersChangedCallback(func() { s.userSyncMgr.TriggerSync(context.Background()) })
	s.authManager.SetSessionsChangedCallback(func() { s.consoleSessionSync.TriggerSync(context.Background()) })
	// In a cluster a session names the node it starts on, which renews it with
	// its identity provider.
	s.authManager.SetSessionNode(func(ctx context.Context) string {
		if !s.clusterManager.IsClusterEnabled() {
			return ""
		}
		nodeID, err := s.clusterManager.GetLocalNodeID(ctx)
		if err != nil {
			return ""
		}
		return nodeID
	})
	s.authManager.SetUserLockedCallback(func(user *auth.User) {
		// Send notification to SSE clients
		notification := &Notification{
			Type:    "user_locked",
			Message: fmt.Sprintf("User %s has been locked due to failed login attempts", user.Username),
			Data: map[string]interface{}{
				"userId":   user.ID,
				"username": user.Username,
				"tenantId": user.TenantID,
			},
			Timestamp: time.Now().Unix(),
			TenantID:  user.TenantID,
		}
		logrus.WithFields(logrus.Fields{
			"user_id":   user.ID,
			"username":  user.Username,
			"tenant_id": user.TenantID,
		}).Info("Sending user locked notification to SSE clients")
		s.notificationHub.SendNotification(notification)
	})

	// A new coordinator holds the state every node is to hold: it sends it now.
	// The inventory reports are its job from here on.
	s.leaderMgr.OnElected(func() {
		s.inventoryWorker.RunSoon()
		s.goWorker("push state as the new coordinator", func() {
			ctx := s.serverCtx
			if ctx == nil {
				ctx = context.Background()
			}
			s.pushStateAsCoordinator(ctx)
		})
	})

	// Connect storage quota alert callback to send SSE + email notifications
	s.authManager.SetStorageQuotaAlertCallback(func(tenantID string, currentBytes, maxBytes int64) {
		s.checkQuotaAlert(tenantID, currentBytes, maxBytes)
	})

	if bqm, ok := buckets.(interface {
		SetBucketQuotaAlertCallback(cb func(tenantID, bucketName string, currentBytes, maxBytes int64))
	}); ok {
		bqm.SetBucketQuotaAlertCallback(func(tenantID, bucketName string, currentBytes, maxBytes int64) {
			s.checkBucketQuotaAlert(tenantID, bucketName, currentBytes, maxBytes)
		})
	}

	if bom, ok := buckets.(interface {
		SetBucketOwnerPolicyCallback(cb func(bucketName, tenantID, ownerID string, created bool))
	}); ok {
		bom.SetBucketOwnerPolicyCallback(s.recordBucketOwnerPolicy)
	}
	if brm, ok := buckets.(interface {
		SetBucketRemovedCallback(cb func(ctx context.Context, tenantID, name string))
	}); ok {
		brm.SetBucketRemovedCallback(s.dropBucketLocalState)
	}
}

// runsClusterJobsHere decides whether this node runs the jobs that act on
// every bucket: lifecycle expiration, inventory reports and scheduled
// replication. Always outside a cluster; only on the coordinator inside one,
// which sends what it writes to the others.
func runsClusterJobsHere(cm interface{ IsClusterEnabled() bool }, leader interface{ IsLeader() bool }) func() bool {
	return func() bool {
		return !cm.IsClusterEnabled() || leader.IsLeader()
	}
}

// SetVersion sets the server version information
func (s *Server) SetVersion(version, commit, date string) {
	s.version = version
	s.commit = commit
	s.buildDate = date
}

// Start starts the MaxIOFS server
func (s *Server) Start(ctx context.Context) error {
	s.serverCtx = ctx

	logrus.WithFields(logrus.Fields{
		"api_address":     s.config.Listen,
		"console_address": s.config.ConsoleListen,
		"data_dir":        s.config.DataDir,
	}).Info("Starting MaxIOFS servers")

	// Before anything reads or writes an object: settle the writes a previous
	// run was cut short in the middle of.
	if err := s.undoInterruptedWrites(ctx); err != nil {
		return err
	}
	s.removeUploadLeftovers()

	s.backfillBucketOwnerPolicies(ctx)

	// An object's ACL is kept with the object; the ACLs once kept by key are
	// moved to the objects that answered with them.
	if adopted, err := object.AdoptKeyACLs(ctx, s.metadataStore); err != nil {
		return fmt.Errorf("moving object ACLs to their objects: %w", err)
	} else if adopted > 0 {
		logrus.WithField("objects", adopted).Info("Object ACLs moved to their objects")
	}

	// The block and mutex profiles are sampled: recording every event takes a
	// fifth of the CPU of a busy server.
	runtime.SetBlockProfileRate(1_000_000) // one sample per millisecond blocked
	runtime.SetMutexProfileFraction(1000)

	// Start metrics collection
	if s.config.Metrics.Enable {
		s.metricsManager.Start(ctx)
	}

	// Start audit log retention job
	if s.config.Audit.Enable && s.auditManager != nil {
		s.auditManager.StartRetentionJob(ctx, s.config.Audit.RetentionDays)
	}

	// Start lifecycle worker (runs every 1 hour)
	s.lifecycleWorker.Start(ctx, 1*time.Hour)

	// Start inventory worker (runs every 1 hour)
	s.inventoryWorker.Start(ctx, 1*time.Hour)
	logrus.Info("Inventory worker started")

	// Start bucket stats reconciler (runs every 15 minutes)
	s.goWorker("stats reconciler", func() { s.startStatsReconciler(ctx, 15*time.Minute) })
	logrus.Info("Bucket stats reconciler started")

	// Start disk space alert monitor (checks every 5 minutes)
	s.startDiskAlertMonitor(ctx)
	s.startPermissionExpiry(ctx)
	logrus.Info("Disk alert monitor started")

	// Start data integrity scrubber (runs every 24 hours)
	s.startIntegrityScrubber(ctx)
	logrus.Info("Integrity scrubber started")

	// Start background encryption worker (converts pre-existing plaintext
	// objects to envelope encryption; load-aware, checkpointed)
	s.startEncryptionWorker(ctx)
	logrus.Info("Encryption worker started")

	// Start expired STS session sweep (hygiene only — signature validation
	// enforces expiry itself, so correctness never depends on this loop)
	s.goWorker("STS session sweep", func() { s.startSTSSessionSweep(ctx, 1*time.Hour) })
	logrus.Info("STS session sweep started")

	// Read the directories of the identity providers set to sync (every hour)
	s.goWorker("directory sync", func() { s.startDirectorySync(ctx) })

	s.startUncleanShutdownReconcile(ctx)

	// Start replication manager
	if s.replicationManager != nil {
		s.replicationManager.Start(ctx)
		logrus.Info("Replication manager started")
	}

	if s.clusterManager != nil && s.clusterManager.IsClusterEnabled() {
		s.startClusterBackgroundServices(ctx)
	}

	// Start API server
	go func() {
		if err := s.startAPIServer(); err != nil && err != http.ErrServerClosed {
			logrus.WithError(err).Error("API server error")
		}
	}()

	// Start console server
	go func() {
		if err := s.startConsoleServer(); err != nil && err != http.ErrServerClosed {
			logrus.WithError(err).Error("Console server error")
		}
	}()

	if s.clusterManager != nil && s.clusterManager.IsClusterEnabled() {
		s.goWorker("cluster server", func() {
			if err := s.startClusterServer(); err != nil && err != http.ErrServerClosed {
				logrus.WithError(err).Error("Cluster server error")
			}
		})
	}

	// Wait for context cancellation
	<-ctx.Done()

	// Graceful shutdown
	return s.shutdown()
}

// startStatsReconciler periodically recalculates object count and total size for
// every bucket by scanning the metadata store. This corrects any counters that may
// have diverged due to missed updates, restarts, or other unexpected conditions.
func (s *Server) startStatsReconciler(ctx context.Context, interval time.Duration) {
	// Initial delay so the server is fully ready before the first run.
	runEvery(ctx, 2*time.Minute, interval, func() {
		s.runTask(ctx, "stats_reconciler", func() error { return s.reconcileBucketStats(ctx) })
	})
}

// reconcileBucketStats iterates all buckets and recalculates their stats, and
// counts in the same scan the objects each retention mode holds. It returns
// the last bucket it could not recalculate.
func (s *Server) reconcileBucketStats(ctx context.Context) error {
	buckets, err := s.metadataStore.ListBuckets(ctx, "")
	if err != nil {
		logrus.WithError(err).Warn("Stats reconciler: failed to list buckets")
		return err
	}

	counting, _ := s.metadataStore.(interface {
		RecalculateBucketStatsCounting(ctx context.Context, tenantID, bucketName string) (metadata.RetentionCounts, error)
	})
	retained := make(map[string]metrics.RetentionCount)
	var failed error
	for _, b := range buckets {
		if ctx.Err() != nil {
			return nil
		}
		var counts metadata.RetentionCounts
		if counting != nil {
			counts, err = counting.RecalculateBucketStatsCounting(ctx, b.TenantID, b.Name)
		} else {
			err = s.metadataStore.RecalculateBucketStats(ctx, b.TenantID, b.Name)
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			logrus.WithFields(logrus.Fields{
				"bucket": b.Name,
				"tenant": b.TenantID,
			}).WithError(err).Warn("Stats reconciler: failed to recalculate bucket stats")
			failed = err
			continue
		}
		if counts.Governance > 0 || counts.Compliance > 0 {
			retained[b.Name] = metrics.RetentionCount{Governance: counts.Governance, Compliance: counts.Compliance}
		}
		// A bucket created, or written by an earlier release, gets its
		// configuration into its marker here.
		s.keepBucketMarker(ctx, b.TenantID, b.Name)
	}
	if counting != nil && s.metricsManager != nil {
		s.metricsManager.UpdateRetentionMetrics(retained)
	}

	s.refreshTenantStorage(ctx)
	logrus.WithField("buckets", len(buckets)).Info("Stats reconciler: completed pass")
	return failed
}

// runEvery runs fn after delay and then every interval, until ctx ends.
func runEvery(ctx context.Context, delay, interval time.Duration, fn func()) {
	for wait := delay; pause(ctx, wait); wait = interval {
		fn()
	}
}

// pause waits for d, and reports whether ctx did not end meanwhile.
func pause(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return ctx.Err() == nil
	}
}

// runTask runs fn as one run of task, told to the task observer unless the
// server is stopping: a run cut short by shutdown is not counted.
func (s *Server) runTask(ctx context.Context, task string, fn func() error) {
	start := time.Now()
	err := fn()
	if ctx.Err() == nil && s.taskObserver != nil {
		s.taskObserver(task, time.Since(start), err != nil)
	}
}

func (s *Server) startAPIServer() error {
	logrus.WithField("address", s.config.Listen).Info("Starting API server")

	if s.config.EnableTLS {
		return s.httpServer.ListenAndServeTLS(s.config.CertFile, s.config.KeyFile)
	}
	return s.httpServer.ListenAndServe()
}

func (s *Server) startConsoleServer() error {
	logrus.WithField("address", s.config.ConsoleListen).Info("Starting console server")

	if s.config.EnableTLS {
		logrus.Info("Console server using TLS")
		return s.consoleServer.ListenAndServeTLS(s.config.CertFile, s.config.KeyFile)
	}
	return s.consoleServer.ListenAndServe()
}

func (s *Server) startClusterServer() error {
	// Only called when cluster is already initialized (certs exist in DB).
	tlsCfg, err := s.clusterManager.GetServerTLSConfig()
	if err != nil {
		return fmt.Errorf("cluster server requires TLS but certs are unavailable: %w", err)
	}

	s.clusterServerMu.Lock()
	if s.shuttingDown.Load() {
		s.clusterServerMu.Unlock()
		return http.ErrServerClosed
	}
	clusterServer := s.clusterServer
	if clusterServer == nil {
		s.clusterServerMu.Unlock()
		return nil
	}
	clusterServer.TLSConfig = tlsCfg
	addr := clusterServer.Addr
	s.clusterServerMu.Unlock()

	logrus.WithField("address", addr).Info("Starting cluster inter-node server (TLS)")
	return clusterServer.ListenAndServeTLS("", "")
}

// startClusterBackgroundServices starts all cluster-mode background goroutines exactly once.
func (s *Server) startClusterBackgroundServices(ctx context.Context) {
	s.clusterBgOnce.Do(func() {
		s.goWorker("cluster health checker", func() { s.clusterManager.StartHealthChecker(ctx) })
		logrus.Info("Cluster health checker started")

		s.clusterManager.StartCertRenewal(ctx)
		logrus.Info("Cluster certificate renewal checker started")

		// The coordinator election runs before the sync managers: they push
		// state between nodes, and knowing who arbitrates comes first.
		if err := s.leaderMgr.EnsureSchema(); err != nil {
			logrus.WithError(err).Error("Could not prepare the coordinator lease table")
		} else {
			s.leaderMgr.Start(ctx)
		}
		for _, service := range []struct {
			name  string
			start func(context.Context)
		}{
			{"Tenant synchronization manager", s.tenantSyncMgr.Start},
			{"User synchronization manager", s.userSyncMgr.Start},
			{"Access key synchronization manager", s.accessKeySyncMgr.Start},
			{"", s.iamSyncMgr.Start},
			{"", s.settingsSyncMgr.Start},
			{"", s.encSecretSync.Start},
			{"STS session synchronization manager", s.stsSessionSyncMgr.Start},
			{"", s.consoleSessionSync.Start},
			{"Bucket permission synchronization manager", s.bucketPermissionSyncMgr.Start},
			{"IDP provider synchronization manager", s.idpProviderSyncMgr.Start},
			{"Group mapping synchronization manager", s.groupMappingSyncMgr.Start},
			{"Group synchronization manager", s.groupSyncMgr.Start},
			{"Deletion log synchronization manager", s.deletionLogSyncMgr.Start},
			{"Global config synchronization manager", s.globalConfigSyncMgr.Start},
			{"HA sync worker", s.haSyncWorker.Start},
			{"Anti-entropy scrubber", s.antiEntropyScrubber.Start},
			{"Dead-node reconciler", s.deadNodeReconciler.Start},
		} {
			service.start(ctx)
			if service.name != "" {
				logrus.Info(service.name + " started")
			}
		}
		s.goWorker("deletion log cleanup", func() {
			cluster.RunDeletionLogCleanup(ctx, s.db, 1*time.Hour, 7*24*time.Hour)
		})
		logrus.Info("Deletion log cleanup started")
		s.startClusterNodeAlertMonitor(ctx)
		logrus.Info("Cluster node alert monitor started")
	})
}

// enableClusterTLS shuts down the current cluster listener and restarts it with TLS.
func (s *Server) enableClusterTLS() error {
	if s.shuttingDown.Load() {
		return errServerShuttingDown
	}

	tlsCfg, err := s.clusterManager.GetServerTLSConfig()
	if err != nil {
		return fmt.Errorf("failed to build cluster TLS config: %w", err)
	}

	s.clusterServerMu.Lock()
	defer s.clusterServerMu.Unlock()
	if s.shuttingDown.Load() {
		return errServerShuttingDown
	}
	if s.clusterServer == nil {
		return nil
	}

	// Gracefully stop the current listener (5 s timeout).
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.clusterServer.Shutdown(shutCtx); err != nil {
		logrus.WithError(err).Warn("Cluster server did not shut down cleanly before TLS restart")
	}

	addr := s.clusterServer.Addr

	// Bind the port synchronously so the caller knows the port is reachable
	// before this function returns.
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("failed to bind cluster port %s: %w", addr, err)
	}
	if s.shuttingDown.Load() {
		_ = ln.Close()
		return errServerShuttingDown
	}

	// Build a fresh http.Server with TLS config.
	clusterServer := &http.Server{
		Addr:              addr,
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	// Re-register cluster routes on the new server.
	clusterServer.Handler = s.clusterHandler()

	// Wrap with TLS and serve in background — port is already bound above.
	tlsListener := tls.NewListener(ln, tlsCfg)
	if !s.goWorker("cluster TLS server", func() {
		if err := clusterServer.Serve(tlsListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logrus.WithError(err).Error("Cluster inter-node server failed after TLS restart")
		}
	}) {
		_ = ln.Close()
		return errServerShuttingDown
	}
	s.clusterServer = clusterServer

	logrus.WithField("address", addr).Info("Cluster inter-node TLS server started (port bound)")
	return nil
}

func (s *Server) shutdown() error {
	logrus.Info("Shutting down servers")
	s.shuttingDown.Store(true)
	s.workers.close()
	s.encWorkers.close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	stopHTTPServer(ctx, "API server", s.httpServer)
	stopHTTPServer(ctx, "console server", s.consoleServer)
	s.stopClusterServer(ctx)

	if s.reg != nil {
		s.reg.stopAll()
	}

	s.stopEncryptionWorkers()
	s.workers.wg.Wait()

	// Stop cluster manager
	if s.clusterManager != nil {
		if err := s.clusterManager.Close(); err != nil {
			logrus.WithError(err).Error("Failed to close cluster manager")
		}
		logrus.Info("Cluster manager stopped")
	}

	// Close audit manager
	if s.auditManager != nil {
		if err := s.auditManager.Close(); err != nil {
			logrus.WithError(err).Error("Failed to close audit manager")
		}
	}

	logrus.Info("Background workers stopped")

	if closer, ok := s.authManager.(interface{ Close() error }); ok {
		if err := closer.Close(); err != nil {
			logrus.WithError(err).Error("Failed to close auth manager")
		}
	}

	// Close storage backend
	if err := s.storageBackend.Close(); err != nil {
		logrus.WithError(err).Error("Failed to close storage backend")
	}

	// Close metadata store (flushes Pebble memtable + WAL to disk)
	// This MUST be last — workers above may still write metadata during their shutdown.
	if err := s.metadataStore.Close(); err != nil {
		logrus.WithError(err).Error("Failed to close metadata store")
	} else {
		logrus.Info("Metadata store closed")
	}

	// Last: the remote outputs buffer, so everything above must be logged first.
	if s.loggingManager != nil {
		s.loggingManager.Close()
	}

	return nil
}

// stopHTTPServer lets srv's requests finish until ctx ends, then closes the
// connections still open: one that does not end must not hold the shutdown.
func stopHTTPServer(ctx context.Context, name string, srv *http.Server) {
	if err := srv.Shutdown(ctx); err != nil {
		logrus.WithError(err).Errorf("The %s did not finish its requests in time; closing their connections", name)
		_ = srv.Close()
	}
}

func (s *Server) stopClusterServer(ctx context.Context) {
	s.clusterServerMu.Lock()
	defer s.clusterServerMu.Unlock()
	if s.clusterServer != nil {
		stopHTTPServer(ctx, "cluster server", s.clusterServer)
	}
}

// shareManagerAdapter adapts share.Manager to the interface expected by api.NewHandler
type shareManagerAdapter struct {
	mgr share.Manager
}

func (sma *shareManagerAdapter) GetShareByObject(ctx context.Context, bucketName, objectKey, tenantID string) (interface{}, error) {
	return sma.mgr.GetShareByObject(ctx, bucketName, objectKey, tenantID)
}

// newRouter is a router that takes paths as they come: a key is any string,
// a//b and a/./b among them, not a path to clean into another.
func newRouter() *mux.Router {
	return mux.NewRouter().SkipClean(true)
}

func (s *Server) setupRoutes() error {
	// Setup API routes (S3 compatible)
	apiRouter := newRouter()

	// Prometheus metrics endpoint, read with the metrics.token setting as a
	// bearer token. Settings are read on each request, so metrics.enabled and
	// the token change without a restart.
	if s.config.Metrics.Enable {
		apiRouter.Handle("/metrics", s.metricsEndpoint(s.metricsManager.GetMetricsHandler())).Methods("GET")
		logrus.Info("Prometheus metrics endpoint enabled at /metrics on S3 API")
	}

	// Create subrouter for authenticated S3 API routes
	s3Router := apiRouter.PathPrefix("/").Subrouter()
	apiHandler := s.newAPIHandler()
	s.apiHandler = apiHandler

	// Start S3 access logger (delivers requests to configured target buckets)
	s.accessLogger = supervise(s.componentRegistry(), "accessLogger", NewBucketAccessLogger(s.bucketManager, s.objectManager, s.bucketTenant))
	s.useS3Middleware(s3Router, apiHandler)

	// AWS STS and IAM query protocols on POST /. Registered before the
	// S3 routes, which only claim GET/HEAD on "/", so the two never compete.
	s3Router.HandleFunc("/", s.handleAWSQueryRequest).Methods("POST")

	// Register API routes on the authenticated subrouter
	apiHandler.RegisterRoutes(s3Router)

	s.httpServer.Handler = logS3APIRequests(s.proxyTrust(), handlers.RecoveryHandler()(
		websiteServingMiddleware(s,
			virtualHostedStyleMiddleware(apiRouter, s.config.PublicAPIURL),
		),
	))

	// Setup console routes (Web UI)
	consoleRouter := newRouter()
	s.setupConsoleRoutes(consoleRouter)
	s.consoleRouter = consoleRouter

	// Wrap the console router with a basePath-stripping handler.
	consoleHandler := withoutBasePath(extractBasePath(s.config.PublicConsoleURL), consoleRouter)
	s.consoleServer.Handler = handlers.RecoveryHandler()(middleware.ConsoleHeaders(s.consoleScriptHash)(consoleHandler))

	// Setup cluster inter-node routes (dedicated port, not exposed to clients)
	if s.clusterServer != nil {
		s.clusterServer.Handler = s.clusterHandler()
	}

	return nil
}

// newAPIHandler is the handler of the S3 API, given what the server has.
func (s *Server) newAPIHandler() *api.Handler {
	// Create a wrapper for shareManager to match the interface expected by api.NewHandler
	shareManagerWrapper := &shareManagerAdapter{mgr: s.shareManager}

	apiHandler := api.NewHandler(
		s.bucketManager,
		s.objectManager,
		s.authManager,
		s.metricsManager,
		s.metadataStore,
		shareManagerWrapper,
		s.config.PublicAPIURL,
		s.config.PublicConsoleURL,
		s.config.ConsoleListen,
		s.config.Storage.Root,
		s.clusterManager,
	)
	apiHandler.SetIAMSTSEndpointResolver(s.iamSTSEndpointForSOSAPI)
	apiHandler.SetTenantUsage(s.tenantStorage)
	apiHandler.SetBackgroundRunner(s.backgroundContext, s.goWorker)
	if s.inventoryManager != nil {
		apiHandler.SetInventoryManager(s.inventoryManager)
	}
	if s.replicationManager != nil {
		apiHandler.SetReplicationManager(s.replicationManager)
	}
	if s.clusterManager != nil {
		apiHandler.SetClusterSpace(s.clusterManager.Space)
		apiHandler.SetUploadRouter(s.clusterManager)
	}
	return apiHandler
}

// useS3Middleware puts on the S3 routes, in this order, what every request
// goes through before its handler.
func (s *Server) useS3Middleware(s3Router *mux.Router, apiHandler *api.Handler) {
	// Apply middleware only to S3 subrouter (not to /metrics)
	// Log every S3 request at Info (logrus) first so "first probe" (e.g. VEEAM capabilities) is visible
	s3Router.Use(middleware.S3RequestLog)
	// S3 HEADERS MUST BE SECOND - ensures headers are present on ALL responses including auth errors
	s3Router.Use(middleware.S3Headers())
	// Every request the S3 API answers is counted, refused ones included: this
	// goes before authentication and the drain gate.
	if s.config.Metrics.Enable {
		s3Router.Use(s.metricsManager.Middleware())
	}
	// A drained node that holds no data serves no S3 request.
	s3Router.Use(s.drainedNodeGate)
	// What bucket policy conditions test: client address and TLS.
	s3Router.Use(s.policyRequestFacts)
	// VERBOSE LOGGING - logs EVERY request with full details
	s3Router.Use(middleware.VerboseLogging())
	s3Router.Use(middleware.CORS())
	s3Router.Use(middleware.TracingMiddleware) // Add tracing for performance metrics
	s3Router.Use(apiHandler.BucketCORSMiddleware)
	s3Router.Use(apiHandler.S3ClientMiddleware)
	// Must run BEFORE SigV4 validation: it supplies the payload hash that AWS
	// STS clients sign but do not send as a header. See stsPayloadHashMiddleware.
	s3Router.Use(stsPayloadHashMiddleware)
	// Cluster proxy auth bypass: if the request is from another cluster node with valid
	// HMAC credentials, extract the forwarded user context and skip SigV4 auth.
	if s.clusterManager != nil {
		s3Router.Use(s.clusterProxyAuth)
	} else {
		// No cluster: the headers mean nothing here and must not reach a handler.
		s3Router.Use(stripClusterHeaders)
	}
	if s.config.Auth.EnableAuth {
		s3Router.Use(s.authManager.Middleware())
		// Per-user S3 API rate limiting (security.ratelimit_api_per_second)
		s3Router.Use(auth.APIRateLimitMiddleware(s.settingsManager, s.apiRateLimiter, func(r *http.Request) string {
			return getClientIP(r, s.proxyTrust())
		}))
	}

	// Enforce maximum upload body size (system.max_upload_size_mb)
	s3Router.Use(s.maxUploadSize)

	// Maintenance mode: block S3 write operations (PUT/DELETE/POST) when enabled.
	s3Router.Use(middleware.MaintenanceModeS3(func() bool {
		enabled, _ := s.settingsManager.GetBool("system.maintenance_mode")
		return enabled
	}))

	// A presigned URL's signer is its user, before the request goes to
	// another node as that user.
	s3Router.Use(apiHandler.AuthenticatePresigned)

	// A request about a bucket that lives on another node goes there.
	s3Router.Use(apiHandler.BucketRoutingMiddleware)

	// S3 access logging: capture every request after auth so the user is in context.
	s3Router.Use(s.s3AccessLoggingMiddleware())
}

// metricsEndpoint serves Prometheus metrics while metrics.enabled is on, to a
// caller with the metrics.token bearer token. Both are read on each request,
// so they change without a restart.
func (s *Server) metricsEndpoint(metricsHandler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if enabled, err := s.settingsManager.GetBool("metrics.enabled"); err == nil && !enabled {
			http.NotFound(w, r)
			return
		}
		token, _ := s.settingsManager.Get("metrics.token")
		if !bearerTokenIs(r, token) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="metrics"`)
			http.Error(w, "metrics need the bearer token set in Settings (metrics.token)", http.StatusUnauthorized)
			return
		}
		metricsHandler.ServeHTTP(w, r)
	})
}

// clusterProxyAuth serves a request another node forwarded as the user it
// names, when it proves it with the cluster token, and skips SigV4 for it. A
// request that does not prove it comes from a node does not get to claim it:
// left in place, X-MaxIOFS-Proxied alone would make the router run it on a
// node that does not own the bucket.
func (s *Server) clusterProxyAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-MaxIOFS-Proxied") == "true" && r.Header.Get("X-MaxIOFS-Node-Hmac") != "" {
			user, proven, refused := s.forwardedUser(r)
			if refused {
				http.Error(w, "Access denied", http.StatusForbidden)
				return
			}
			if proven {
				ctx := context.WithValue(r.Context(), "user", user)
				next.ServeHTTP(w, r.WithContext(withForwardedFacts(ctx, r)))
				return
			}
		}
		cluster.StripInternalClusterHeaders(r)
		next.ServeHTTP(w, r)
	})
}

// forwardedUser is the user another node forwarded r as, proven when r is
// signed with the cluster token. With STS credentials it is their session's
// user, refused when that is not the user named.
func (s *Server) forwardedUser(r *http.Request) (user *auth.User, proven, refused bool) {
	config, err := s.clusterManager.GetConfig(r.Context())
	if err != nil {
		return nil, false, false
	}
	userID, tenantID, rolesStr, ok := cluster.ValidateClusterProxyAuth(r, config.ClusterToken)
	if !ok {
		return nil, false, false
	}
	user = &auth.User{ID: userID, TenantID: tenantID, Roles: []string{}}
	if rolesStr != "" {
		user.Roles = strings.Split(rolesStr, ",")
	}
	key := r.Header.Get("X-MaxIOFS-STS-Access-Key")
	if key == "" {
		return user, true, false
	}
	token := r.Header.Get("X-Amz-Security-Token")
	if token == "" {
		token = r.URL.Query().Get("X-Amz-Security-Token")
	}
	stsUser, err := s.authManager.AuthorizeSTSRequest(r.Context(), key, token, r)
	if err != nil || stsUser == nil || stsUser.ID != userID || stsUser.TenantID != tenantID {
		return nil, false, true
	}
	return stsUser, true, false
}

// stripClusterHeaders drops the headers only a node may send.
func stripClusterHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cluster.StripInternalClusterHeaders(r)
		next.ServeHTTP(w, r)
	})
}

// maxUploadSize bounds the body of a PUT or POST by system.max_upload_size_mb,
// 5 GB when it is not set.
func (s *Server) maxUploadSize(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut || r.Method == http.MethodPost {
			maxMB := 5120
			if v, err := s.settingsManager.GetInt("system.max_upload_size_mb"); err == nil && v > 0 {
				maxMB = v
			}
			r.Body = http.MaxBytesReader(w, r.Body, int64(maxMB)*1024*1024)
		}
		next.ServeHTTP(w, r)
	})
}

// withoutBasePath serves the console under basePath, the path of the public
// console URL: handler sees the paths without it.
func withoutBasePath(basePath string, handler http.Handler) http.Handler {
	if basePath == "/" || basePath == "" {
		return handler
	}
	prefix := strings.TrimSuffix(basePath, "/")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rest, ok := strings.CutPrefix(r.URL.Path, prefix); ok && (rest == "" || rest[0] == '/') {
			r.URL.Path = cmp.Or(rest, "/")
			r.URL.RawPath = strings.TrimPrefix(r.URL.RawPath, prefix)
		}
		handler.ServeHTTP(w, r)
	})
}

// keepOnHangUp serves a sync push with a context that does not end when the
// sending node hangs up: a batch received whole is stored whole.
func keepOnHangUp(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h(w, r.WithContext(context.WithoutCancel(r.Context())))
	}
}

// setupClusterRoutes registers all inter-node cluster communication routes on the
// dedicated cluster port (default :8082).
// clusterHandler serves the cluster port: the nodes' own API, and the S3
// requests they send on, which the S3 API authenticates.
func (s *Server) clusterHandler() http.Handler {
	router := newRouter()
	s.setupClusterRoutes(router)
	return handlers.RecoveryHandler()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-MaxIOFS-Proxied") == "true" {
			r.TLS = nil // the nodes' connection, not the client's
			s.httpServer.Handler.ServeHTTP(w, r)
			return
		}
		router.ServeHTTP(w, r)
	}))
}

func (s *Server) setupClusterRoutes(router *mux.Router) {
	if s.clusterManager == nil {
		return
	}

	router.HandleFunc("/health", s.handleAPIHealth).Methods("GET")

	clusterAuth := middleware.NewClusterAuthMiddleware(s.db)
	hmac := router.PathPrefix("/api/internal/cluster").Subrouter()
	hmac.Use(clusterAuth.ClusterAuth)
	hmac.HandleFunc("/peer-node", s.handleRegisterPeerNode).Methods("POST")
	hmac.HandleFunc("/tenant-sync", keepOnHangUp(s.handleReceiveTenantSync)).Methods("POST")
	hmac.HandleFunc("/tenant-delete-sync", keepOnHangUp(s.handleReceiveTenantDeleteSync)).Methods("POST")
	hmac.HandleFunc("/user-sync", keepOnHangUp(s.handleReceiveUserSync)).Methods("POST")
	hmac.HandleFunc("/oauth-exchange", s.handleClusterOAuthExchange).Methods("GET")
	hmac.HandleFunc("/console-session-renew", s.handleClusterSessionRenew).Methods("POST")
	hmac.HandleFunc("/user-delete-sync", keepOnHangUp(s.handleReceiveUserDeleteSync)).Methods("POST")
	hmac.HandleFunc("/access-key-sync", keepOnHangUp(s.handleReceiveAccessKeySync)).Methods("POST")
	hmac.HandleFunc("/access-key-delete-sync", keepOnHangUp(s.handleReceiveAccessKeyDeleteSync)).Methods("POST")
	hmac.HandleFunc("/sts-session-sync", keepOnHangUp(s.handleReceiveSTSSessionSync)).Methods("POST")
	hmac.HandleFunc("/console-session-sync", keepOnHangUp(s.handleReceiveConsoleSessionSync)).Methods("POST")
	hmac.HandleFunc("/iam-sync", keepOnHangUp(s.handleReceiveIAMSync)).Methods("POST")
	hmac.HandleFunc("/settings-sync", keepOnHangUp(s.handleReceiveSettingsSync)).Methods("POST")
	hmac.HandleFunc("/leader-lease", s.handleLeaderLease).Methods("POST")
	hmac.PathPrefix("/console-write").HandlerFunc(s.handleCoordinatorWrite).Methods("POST", "PUT", "DELETE", "PATCH")
	hmac.HandleFunc("/bucket-permission-sync", keepOnHangUp(s.handleReceiveBucketPermissionSync)).Methods("POST")
	hmac.HandleFunc("/bucket-permission-delete-sync", keepOnHangUp(s.handleReceiveBucketPermissionDeleteSync)).Methods("POST")
	hmac.HandleFunc("/idp-provider-sync", keepOnHangUp(s.handleReceiveIDPProviderSync)).Methods("POST")
	hmac.HandleFunc("/idp-provider-delete-sync", keepOnHangUp(s.handleReceiveIDPProviderDeleteSync)).Methods("POST")
	hmac.HandleFunc("/group-mapping-sync", keepOnHangUp(s.handleReceiveGroupMappingSync)).Methods("POST")
	hmac.HandleFunc("/group-mapping-delete-sync", keepOnHangUp(s.handleReceiveGroupMappingDeleteSync)).Methods("POST")
	hmac.HandleFunc("/group-sync", keepOnHangUp(s.handleReceiveGroupSync)).Methods("POST")
	hmac.HandleFunc("/group-delete-sync", keepOnHangUp(s.handleReceiveGroupDeleteSync)).Methods("POST")
	hmac.HandleFunc("/global-config-sync", keepOnHangUp(s.handleReceiveGlobalConfigSync)).Methods("POST")
	hmac.HandleFunc("/node-list-sync", keepOnHangUp(s.handleReceiveNodeListSync)).Methods("POST")
	hmac.HandleFunc("/deletion-log-sync", keepOnHangUp(s.handleReceiveDeletionLogSync)).Methods("POST")
	hmac.HandleFunc("/kek-sync", keepOnHangUp(s.handleReceiveKEKSync)).Methods("POST")
	hmac.HandleFunc("/encryption-secret", s.handleEncryptionSecretFingerprint).Methods("GET")
	hmac.HandleFunc("/encryption-secret", s.handleReceiveEncryptionSecret).Methods("POST")
	hmac.HandleFunc("/ca-key", s.handleGetCAKey).Methods("GET")
	hmac.HandleFunc("/audit-logs", s.handleGetLocalAuditLogs).Methods("GET")
	hmac.HandleFunc("/ha/objects/{key:(?s:.*)}", s.handleHAGetObject).Methods("GET")
	hmac.HandleFunc("/ha/objects/{key:(?s:.*)}", s.handleHAReceivePut).Methods("PUT")
	hmac.HandleFunc("/ha/objects/{key:(?s:.*)}", s.handleHAReceiveDelete).Methods("DELETE")
	hmac.HandleFunc("/ha/shards/{key:(?s:.*)}", s.handleHAGetShard).Methods("GET")
	hmac.HandleFunc("/ha/shards/{key:(?s:.*)}", s.handleHAReceiveShard).Methods("PUT")
	hmac.HandleFunc("/ha/shards/{key:(?s:.*)}", s.handleHADeleteShard).Methods("DELETE")
	hmac.HandleFunc("/ha/metadata-op", s.handleHAReceiveMetadataOp).Methods("POST")
	hmac.HandleFunc("/ha/checksum-batch", s.handleHAChecksumBatch).Methods("POST")
	hmac.HandleFunc("/ha/multipart-uploads", s.handleHAListMultipartUploads).Methods("GET")
	hmac.HandleFunc("/ha/object-entry", s.handleHAReceiveObjectEntry).Methods("PUT")
	hmac.HandleFunc("/ha/object-entry", s.handleHAGetObjectEntry).Methods("GET")
	hmac.HandleFunc("/ha/bucket-state", s.handleHABucketState).Methods("POST")
	hmac.HandleFunc("/ha/row-states", s.handleHARowStates).Methods("POST")

	logrus.WithField("address", s.clusterServer.Addr).Info("Cluster inter-node routes registered")
}

func (s *Server) setupConsoleRoutes(router *mux.Router) {
	logrus.WithField("public_console_url", s.config.PublicConsoleURL).Info("Setting up console routes")

	frontendHandler, err := s.setupEmbeddedFrontend()
	if err != nil {
		logrus.WithError(err).Fatal("Failed to setup embedded frontend - frontend must be built and embedded")
		return
	}

	// Routes match the path as sent, a key's "/" sent as %2F: x%2Ftags is the
	// object x/tags, not the tags of x. Set before the subrouters, which copy it.
	router.UseEncodedPath()
	router.Use(unescapeRouteVars)

	router.HandleFunc("/api/v1", s.handleAPIRoot).Methods("GET", "OPTIONS")
	router.HandleFunc("/api/v1/", s.handleAPIRoot).Methods("GET", "OPTIONS")

	apiRouter := router.PathPrefix("/api/v1").Subrouter()
	apiRouter.Use(middleware.TracingMiddleware)
	s.setupConsoleAPIRoutes(apiRouter)
	// Without it an unknown API path answers 200 with the console's page.
	apiRouter.PathPrefix("/").HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		s.writeError(w, "Not found", http.StatusNotFound)
	})

	s.RegisterProfilingRoutes(router)

	router.PathPrefix("/").Handler(frontendHandler)
}

// unescapeRouteVars decodes the variables of a route matched on the path as
// sent.
func unescapeRouteVars(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		vars := mux.Vars(r)
		for name, value := range vars {
			if unescaped, err := url.PathUnescape(value); err == nil {
				vars[name] = unescaped
			}
		}
		next.ServeHTTP(w, r)
	})
}

// logS3APIRequests writes one line per request to the S3 API: what was asked,
// who asked it, how it ended and how long it took. Everything needed to follow
// a client through the log, and nothing repeated from the request itself. A
// request refused (403) is a warning that says why.
func logS3APIRequests(trust proxyTrust, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		recorder := &s3StatusRecorder{ResponseWriter: w, status: http.StatusOK}
		r = r.WithContext(auth.WithOutcome(r.Context()))
		var received *countedBody
		if r.Body != nil && r.Body != http.NoBody {
			received = &countedBody{ReadCloser: r.Body}
			r.Body = received
		}
		next.ServeHTTP(recorder, r)

		fields := logrus.Fields{
			"method":      r.Method,
			"path":        r.URL.Path,
			"status":      recorder.status,
			"bytes":       recorder.written,
			"duration_ms": time.Since(started).Milliseconds(),
			"remote":      clientAddr(r, trust),
			"ua":          r.Header.Get("User-Agent"),
		}
		if query := r.URL.RawQuery; query != "" {
			fields["query"] = auth.LoggedQuery(query)
		}
		if key := accessKeyOfRequest(r); key != "" {
			fields["access_key"] = key
		}
		if received != nil && received.n.Load() > 0 {
			fields["received"] = received.n.Load()
		}
		if version := recorder.Header().Get("x-amz-version-id"); version != "" {
			fields["version_id"] = version
		}
		if etag := recorder.Header().Get("ETag"); etag != "" {
			fields["etag"] = etag
		}
		outcome := auth.OutcomeOf(r.Context())
		if outcome.Code != "" {
			fields["error"], fields["error_message"] = outcome.Code, outcome.Message
		}
		if recorder.status != http.StatusForbidden {
			logrus.WithFields(fields).Info("S3 request")
			return
		}
		if outcome.Code == "AccessDenied" && outcome.Reason != "" {
			fields["user"], fields["action"], fields["resource"], fields["reason"] = outcome.User, outcome.Action, outcome.Resource, outcome.Reason
		}
		logrus.WithFields(fields).Warn("S3 request")
	})
}

// countedBody counts the bytes a request's body gave.
type countedBody struct {
	io.ReadCloser
	n atomic.Int64
}

func (b *countedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.n.Add(int64(n))
	return n, err
}

// s3StatusRecorder remembers what was answered, which the handler knows and the
// logger otherwise cannot see.
type s3StatusRecorder struct {
	http.ResponseWriter
	status  int
	written int64
}

func (r *s3StatusRecorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

func (r *s3StatusRecorder) Write(b []byte) (int, error) {
	n, err := r.ResponseWriter.Write(b)
	r.written += int64(n)
	return n, err
}

// accessKeyOfRequest names the credential a request was signed with, taken from
// the credential scope. The signature is deliberately left out of the log.
func accessKeyOfRequest(r *http.Request) string {
	credential := ""
	if header := r.Header.Get("Authorization"); strings.Contains(header, "Credential=") {
		credential = strings.SplitN(strings.SplitN(header, "Credential=", 2)[1], ",", 2)[0]
	} else if query := r.URL.Query().Get("X-Amz-Credential"); query != "" {
		credential = query
	} else if legacy := r.URL.Query().Get("AWSAccessKeyId"); legacy != "" {
		return legacy
	}
	if credential == "" {
		return ""
	}
	return strings.SplitN(credential, "/", 2)[0]
}

// publicHost is the host name, without its port, of a public URL.
func publicHost(publicURL string) string {
	if parsed, err := url.Parse(publicURL); err == nil {
		return parsed.Hostname()
	}
	return ""
}

// requestHost is the host name a request is sent to, without its port.
func requestHost(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.Host); err == nil {
		return host
	}
	return r.Host
}

// hostBucket is the bucket of a host "{bucket}.{base}", periods in it too, or
// "" for a host not under base.
func hostBucket(host, base string) string {
	if base == "" || !strings.HasSuffix(host, "."+base) {
		return ""
	}
	return strings.TrimSuffix(host, "."+base)
}

// virtualHostedStyleMiddleware rewrites virtual-hosted-style S3 requests to path-style
func virtualHostedStyleMiddleware(next http.Handler, publicAPIURL string) http.Handler {
	s3Host := publicHost(publicAPIURL)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bucketName := hostBucket(requestHost(r), s3Host)
		if bucketName == "" {
			next.ServeHTTP(w, r)
			return
		}

		// Rewrite the URL path by prepending the bucket name so Gorilla Mux
		// can match the existing "/{bucket}/..." routes.
		oldPath := r.URL.Path
		newPath := "/" + bucketName + oldPath
		ctx := auth.WithOriginalSigV4Path(r.Context(), oldPath)
		r2 := r.Clone(ctx)
		r2.URL.Path = newPath
		if r.URL.RawPath != "" {
			r2.URL.RawPath = "/" + bucketName + r.URL.RawPath
		}

		logrus.WithFields(logrus.Fields{
			"host":    r.Host,
			"bucket":  bucketName,
			"oldPath": oldPath,
			"newPath": newPath,
		}).Debug("Virtual-hosted-style request rewritten to path-style")

		next.ServeHTTP(w, r2)
	})
}

// websiteServingMiddleware intercepts requests whose Host header matches
// "{bucket}.{websiteHostname}" and serves them as static websites without
// requiring S3 authentication.  All other requests pass through to next.
func websiteServingMiddleware(s *Server, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		websiteHostname := s.config.WebsiteHostname
		reqHost := requestHost(r)
		bucketName := hostBucket(reqHost, websiteHostname)
		if bucketName == "" {
			next.ServeHTTP(w, r)
			return
		}
		// The S3 host under the website host is the S3 API's, its buckets too.
		if s3Host := publicHost(s.config.PublicAPIURL); len(s3Host) > len(websiteHostname) &&
			(reqHost == s3Host || hostBucket(reqHost, s3Host) != "") {
			next.ServeHTTP(w, r)
			return
		}

		// Only GET and HEAD are meaningful on a website endpoint.
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "405 Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}

		s.handleWebsiteRequest(w, r, bucketName)
	})
}

// s3ErrorXML is the S3-compatible error response for website endpoint.
// When the bucket has no website config (or bucket not found), we return 403 AccessDenied
// so it looks like a normal permission denial instead of revealing bucket/website state.
type s3ErrorXML struct {
	XMLName   xml.Name `xml:"Error"`
	Code      string   `xml:"Code"`
	Message   string   `xml:"Message"`
	Resource  string   `xml:"Resource,omitempty"`
	RequestID string   `xml:"RequestId"`
	HostID    string   `xml:"HostId"`
}

// writeWebsiteAccessDenied sends 403 with S3-style XML so the endpoint behaves like
// the S3 API when access is denied (no hint that the bucket exists or that website is disabled).
func (s *Server) writeWebsiteAccessDenied(w http.ResponseWriter, r *http.Request) {
	reqID := fmt.Sprintf("%d", time.Now().UnixNano())
	hostID := r.Host
	if hostID == "" {
		hostID = "unknown"
	}
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("X-Amz-Request-Id", reqID)
	w.Header().Set("X-Amz-Id-2", hostID)
	w.Header().Set("Date", time.Now().UTC().Format(http.TimeFormat))
	w.WriteHeader(http.StatusForbidden)
	if r.Method == http.MethodHead {
		return
	}
	w.Write([]byte(xml.Header))
	body := s3ErrorXML{
		Code:      "AccessDenied",
		Message:   "Access Denied.",
		RequestID: reqID,
		HostID:    hostID,
	}
	_ = xml.NewEncoder(w).Encode(body)
}

// handleWebsiteRequest serves a static website request for the given bucket.
func (s *Server) handleWebsiteRequest(w http.ResponseWriter, r *http.Request, bucketName string) {
	ctx := r.Context()
	bucketMeta, err := s.metadataStore.GetBucketByName(ctx, bucketName)
	if err != nil || bucketMeta == nil || bucketMeta.Website == nil || !s.authManager.TenantActive(ctx, bucketMeta.TenantID) {
		s.writeWebsiteAccessDenied(w, r)
		return
	}
	website := bucketMeta.Website
	bucketPath := buildBucketPath(bucketMeta.TenantID, bucketName)
	objectKey := websiteKey(r.URL.Path, website.IndexDocument)

	// Rules on a key prefix redirect before any page is looked up.
	if s.redirectWebsite(w, r, website.RoutingRules, objectKey, "") {
		return
	}
	// A folder named without its trailing slash serves its index document.
	if s.serveWebsiteObject(w, r, bucketPath, objectKey, http.StatusOK) ||
		s.serveWebsiteObject(w, r, bucketPath, objectKey+"/"+website.IndexDocument, http.StatusOK) {
		return
	}
	s.writeWebsiteNotFound(w, r, website, bucketPath, objectKey)
}

// writeWebsiteNotFound answers a page a website does not have: a rule on the
// error code redirects it, or else the error document is served with 404, as
// in AWS, or else a page of its own.
func (s *Server) writeWebsiteNotFound(w http.ResponseWriter, r *http.Request, website *metadata.WebsiteMetadata, bucketPath, objectKey string) {
	if s.redirectWebsite(w, r, website.RoutingRules, objectKey, "404") {
		return
	}
	if website.ErrorDocument != "" && s.serveWebsiteObject(w, r, bucketPath, website.ErrorDocument, http.StatusNotFound) {
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	if r.Method != http.MethodHead {
		fmt.Fprintf(w, "<html><body><h1>404 Not Found</h1><p>The requested resource %s was not found.</p></body></html>", html.EscapeString(strconv.Quote(r.URL.Path)))
	}
}

// websiteKey is the key a website URL path names: a folder's names its index
// document.
func websiteKey(urlPath, indexDocument string) string {
	clean := path.Clean("/" + urlPath)
	if clean == "/" || strings.HasSuffix(urlPath, "/") {
		clean = path.Join(clean, indexDocument)
	}
	return strings.TrimPrefix(clean, "/")
}

// redirectWebsite redirects a request by the first routing rule it meets.
func (s *Server) redirectWebsite(w http.ResponseWriter, r *http.Request, rules []metadata.WebsiteRoutingRuleMetadata, key, errorCode string) bool {
	for _, rule := range rules {
		if !websiteRuleApplies(rule, key, errorCode) {
			continue
		}
		target, code := websiteRedirectTarget(rule, key, r.Host)
		http.Redirect(w, r, target, code) //nolint:gosec // G710: the bucket's routing rule
		return true
	}
	return false
}

// websiteRuleApplies reports whether a routing rule redirects a key: under the
// rule's prefix, with the error code the rule names ("" while it has none),
// and the rule saying where to.
func websiteRuleApplies(rule metadata.WebsiteRoutingRuleMetadata, key, errorCode string) bool {
	redirect := rule.Redirect
	return rule.Condition.HTTPErrorCodeReturnedEquals == errorCode &&
		strings.HasPrefix(key, rule.Condition.KeyPrefixEquals) &&
		(redirect.ReplaceKeyPrefixWith != "" || redirect.ReplaceKeyWith != "" || redirect.HostName != "" || redirect.Protocol != "")
}

// websiteRedirectTarget is where a routing rule sends a key, and with what
// status. The prefix replaced is the rule's, "" without one, as in AWS.
func websiteRedirectTarget(rule metadata.WebsiteRoutingRuleMetadata, key, host string) (string, int) {
	redirect := rule.Redirect
	target := key
	if redirect.ReplaceKeyWith != "" {
		target = redirect.ReplaceKeyWith
	} else if redirect.ReplaceKeyPrefixWith != "" {
		target = redirect.ReplaceKeyPrefixWith + strings.TrimPrefix(key, rule.Condition.KeyPrefixEquals)
	}
	code := http.StatusMovedPermanently
	if redirect.HTTPRedirectCode == "302" {
		code = http.StatusFound
	}
	return cmp.Or(redirect.Protocol, "https") + "://" + cmp.Or(redirect.HostName, host) + "/" + target, code
}

// serveWebsiteObject streams an object of a website with the status given;
// false when there is none to serve.
func (s *Server) serveWebsiteObject(w http.ResponseWriter, r *http.Request, bucketPath, key string, statusCode int) bool {
	obj, reader, err := s.objectManager.GetObject(r.Context(), bucketPath, key)
	if err != nil {
		return false
	}
	defer reader.Close() //nolint:errcheck
	contentType := obj.ContentType
	if contentType == "" {
		contentType = cmp.Or(mime.TypeByExtension(path.Ext(key)), "application/octet-stream")
	}
	w.Header().Set("Content-Type", contentType)
	if obj.ETag != "" {
		w.Header().Set("ETag", s3compat.QuoteETag(obj.ETag))
	}
	w.Header().Set("Last-Modified", obj.LastModified.UTC().Format(http.TimeFormat))
	w.Header().Set("Content-Length", fmt.Sprintf("%d", obj.Size))
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Header().Set("x-amz-website-redirect-location", "")
	w.WriteHeader(statusCode)
	if r.Method != http.MethodHead {
		io.Copy(w, reader) //nolint:errcheck
	}
	return true
}

// objectManagerAdapter adapts object.Manager to replication.ObjectManager interface
type objectManagerAdapter struct {
	mgr object.Manager
}

// replicationBucketPath is where the object manager keeps a replication
// rule's bucket: under its tenant, if it has one.
func replicationBucketPath(tenantID, bucket string) string {
	if tenantID == "" {
		return bucket
	}
	return tenantID + "/" + bucket
}

func (oma *objectManagerAdapter) GetObject(ctx context.Context, tenantID, bucket, key string) (io.ReadCloser, int64, string, map[string]string, error) {
	// Get object using the object manager
	obj, reader, err := oma.mgr.GetObject(ctx, replicationBucketPath(tenantID, bucket), key)
	if err != nil {
		return nil, 0, "", nil, err
	}

	return reader, obj.Size, obj.ContentType, obj.Metadata, nil
}

func (oma *objectManagerAdapter) GetObjectMetadata(ctx context.Context, tenantID, bucket, key string) (int64, string, map[string]string, error) {
	obj, err := oma.mgr.GetObjectMetadata(ctx, replicationBucketPath(tenantID, bucket), key)
	if err != nil {
		return 0, "", nil, err
	}

	return obj.Size, obj.ContentType, obj.Metadata, nil
}

// bucketListerAdapter adapts object.Manager to replication.BucketLister interface
type bucketListerAdapter struct {
	mgr object.Manager
}

func (bla *bucketListerAdapter) ListObjects(ctx context.Context, tenantID, bucket, prefix, marker string, maxKeys int) ([]string, string, error) {
	result, err := bla.mgr.ListObjects(ctx, replicationBucketPath(tenantID, bucket), prefix, "", marker, maxKeys)
	if err != nil {
		return nil, "", err
	}

	// Extract just the keys from the result
	keys := make([]string, 0, len(result.Objects))
	for _, obj := range result.Objects {
		keys = append(keys, obj.Key)
	}
	if !result.IsTruncated {
		return keys, "", nil
	}
	next := result.NextMarker
	if next == "" && len(keys) > 0 {
		next = keys[len(keys)-1]
	}
	return keys, next, nil
}
