package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	outletmw "github.com/bengobox/pos-service/internal/http/middleware"
	"net/http"
	"os"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/schema"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/nats-io/nats.go"
	"github.com/redis/go-redis/v9"
	"github.com/shopspring/decimal"
	"go.uber.org/zap"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/Bengo-Hub/httpware"
	"github.com/Bengo-Hub/httpware/objectstore"
	"github.com/Bengo-Hub/httpware/tenantexport"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	eventslib "github.com/Bengo-Hub/shared-events"
	"github.com/Bengo-Hub/shared-service-client/crm"
	"github.com/bengobox/pos-service/internal/audit"
	"github.com/bengobox/pos-service/internal/config"
	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/migrate"
	handlers "github.com/bengobox/pos-service/internal/http/handlers"
	router "github.com/bengobox/pos-service/internal/http/router"
	"github.com/bengobox/pos-service/internal/modules/approvals"
	"github.com/bengobox/pos-service/internal/modules/cashcontrol"
	catalogmodule "github.com/bengobox/pos-service/internal/modules/catalog"
	"github.com/bengobox/pos-service/internal/modules/customers"
	"github.com/bengobox/pos-service/internal/modules/documents"
	"github.com/bengobox/pos-service/internal/modules/identity"
	inventorymodule "github.com/bengobox/pos-service/internal/modules/inventory"
	kdsmodule "github.com/bengobox/pos-service/internal/modules/kds"
	"github.com/bengobox/pos-service/internal/modules/kdsroute"
	notifmodule "github.com/bengobox/pos-service/internal/modules/notifications"
	ordermodule "github.com/bengobox/pos-service/internal/modules/orders"
	paymentmodule "github.com/bengobox/pos-service/internal/modules/payments"
	"github.com/bengobox/pos-service/internal/modules/printing"
	promommodule "github.com/bengobox/pos-service/internal/modules/promotions"
	rbacmodule "github.com/bengobox/pos-service/internal/modules/rbac"
	"github.com/bengobox/pos-service/internal/modules/returns"
	"github.com/bengobox/pos-service/internal/modules/reversals"
	"github.com/bengobox/pos-service/internal/modules/saledelete"
	"github.com/bengobox/pos-service/internal/modules/saleedit"
	shiftsmodule "github.com/bengobox/pos-service/internal/modules/shifts"
	"github.com/bengobox/pos-service/internal/modules/staffcredit"
	"github.com/bengobox/pos-service/internal/modules/tenant"
	treasurymodule "github.com/bengobox/pos-service/internal/modules/treasury"
	webhookmodule "github.com/bengobox/pos-service/internal/modules/webhooks"
	"github.com/bengobox/pos-service/internal/modules/yearrecap"
	"github.com/bengobox/pos-service/internal/platform/database"
	"github.com/bengobox/pos-service/internal/platform/erp"
	"github.com/bengobox/pos-service/internal/platform/events"
	logisticsclient "github.com/bengobox/pos-service/internal/platform/logistics"
	orderingclient "github.com/bengobox/pos-service/internal/platform/ordering"
	"github.com/bengobox/pos-service/internal/platform/scheduler"
	"github.com/bengobox/pos-service/internal/platform/subscriptions"
	webhookspkg "github.com/bengobox/pos-service/internal/platform/webhooks"
	"github.com/bengobox/pos-service/internal/rolesync"
	"github.com/bengobox/pos-service/internal/shared/logger"
)

type App struct {
	cfg                *config.Config
	log                *zap.Logger
	httpServer         *http.Server
	db                 *pgxpool.Pool
	entClient          *ent.Client
	cache              *redis.Client
	events             *nats.Conn
	outboxPublisher    *eventslib.Publisher
	webhookWorker      *webhookmodule.DeliveryWorker
	shiftAutoEndWorker *shiftsmodule.AutoEndWorker
	// returnsSvc retries return credit notes that did not reach treasury (returns/credit_note_retry.go).
	returnsSvc                     *returns.Service
	saleFinalizedReconciler        *paymentmodule.SaleFinalizedReconciler
	treasuryIntentReconciler       *paymentmodule.TreasuryIntentReconciler
	staffPurchaseRetry             *staffcredit.RetryJob
	folioIntentRetry               *paymentmodule.Service // desk folio intents that failed (S2-20 M-10)
	kdsHub                         *kdsmodule.Hub
	printHub                       *printing.Hub
	notifHub                       *notifmodule.Hub
	layawayReminderScheduler       *scheduler.LayawayReminderScheduler
	arDriftAuditScheduler          *paymentmodule.ARDriftAuditScheduler
	creditSettlementSyncReconciler *paymentmodule.CreditSettlementSyncReconciler
	roomNightlyBillingScheduler    *scheduler.RoomNightlyBillingScheduler
	damageReportReminderScheduler  *scheduler.DamageReportReminderScheduler
	// customerReconciler links loyalty accounts and client records saved while the CRM was down.
	customerReconciler *customers.Reconciler
	// roleSync pushes the pos role catalogue to auth-api (internal/rolesync): once at start, again
	// on a custom role change.
	roleSync *rolesync.Syncer
}

// newReadOnlyEntClient opens a separate Ent client against cfg.ReadOnlyURL (a read replica, via
// pgbouncer's pos_ro alias in prod) for the read-routing described on readEntClient in New(). A
// smaller pool than the primary's — this backs a handful of specific endpoints, not general
// traffic. No migration/schema management here; the replica streams the primary's schema.
//
// The raw *sql.DB is returned too, for the one read that is a hand-built SQL statement rather
// than an Ent query (the All-Sales footer's SQL aggregate, orders.SummaryAggregatesSQL).
func newReadOnlyEntClient(cfg config.PostgresConfig) (*ent.Client, *sql.DB, error) {
	sqlDB, err := sql.Open("pgx", cfg.ReadOnlyURL)
	if err != nil {
		return nil, nil, fmt.Errorf("sql open for read-replica ent client: %w", err)
	}
	if err := sqlDB.Ping(); err != nil {
		_ = sqlDB.Close()
		return nil, nil, fmt.Errorf("read-replica ping: %w", err)
	}
	maxOpen := cfg.MaxOpenConns / 2
	if maxOpen < 2 {
		maxOpen = 2
	}
	sqlDB.SetMaxOpenConns(maxOpen)
	sqlDB.SetMaxIdleConns(cfg.MaxIdleConns)
	sqlDB.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	sqlDB.SetConnMaxIdleTime(1 * time.Minute)
	drv := entsql.OpenDB(dialect.Postgres, sqlDB)
	return ent.NewClient(ent.Driver(drv)), sqlDB, nil
}

func New(ctx context.Context) (*App, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}

	log, err := logger.New(cfg.App.Env)
	if err != nil {
		return nil, fmt.Errorf("logger init: %w", err)
	}

	dbPool, err := database.NewPool(ctx, cfg.Postgres)
	if err != nil {
		return nil, fmt.Errorf("postgres init: %w", err)
	}

	redisClient, redisErr := sharedcache.NewRedis(ctx, sharedcache.RedisConfig{
		Addr: cfg.Redis.Addr, Username: cfg.Redis.Username, Password: cfg.Redis.Password,
		DB: cfg.Redis.DB, TLS: cfg.Redis.TLSRequired, DialTimeout: cfg.Redis.DialTimeout,
	})
	if redisErr != nil {
		log.Warn("redis not reachable at startup", zap.Error(redisErr))
	}
	// Scheduled jobs and reconcilers run once per period fleet-wide (sharedcache.ClaimPeriod),
	// and one-off side effects are claimed once (sharedcache.ClaimOnce).
	sharedcache.SetLeaseClient(redisClient)

	natsConn, err := events.Connect(cfg.Events)
	if err != nil {
		log.Warn("event bus connection failed", zap.Error(err))
	}
	// One cross-replica relay for the KDS, print-agent and notification hubs.
	var relay *eventslib.Broadcaster
	if natsConn != nil {
		relay = eventslib.NewBroadcaster(log, natsConn, "pos")
		// Outlet-setting and maintenance-window caches clear on every replica on write.
		outletmw.SetCacheInvalidator(relay)
		// Drop revoked/rotated API keys from every validator on this pod at once.
		_ = eventslib.NewBroadcaster(log, natsConn, "auth").Subscribe("apikey.changed", func(m eventslib.BroadcastMessage) {
			authclient.InvalidateAPIKeyHash(string(m.Data))
		})
	}

	healthHandler := handlers.NewHealthHandler(log, dbPool, redisClient, natsConn)

	// Initialize auth-service JWT validator
	var authMiddleware *authclient.AuthMiddleware
	authConfig := authclient.DefaultConfig(
		cfg.Auth.JWKSUrl,
		cfg.Auth.Issuer,
		cfg.Auth.Audience,
	)
	authConfig.CacheTTL = cfg.Auth.JWKSCacheTTL
	authConfig.RefreshInterval = cfg.Auth.JWKSRefreshInterval

	validator, err := authclient.NewValidator(authConfig)
	if err != nil {
		return nil, fmt.Errorf("auth validator init: %w", err)
	}
	if cfg.Auth.EnableAPIKeyAuth {
		apiKeyValidator := authclient.NewAPIKeyValidator(cfg.Auth.ServiceURL, nil)
		authMiddleware = authclient.NewAuthMiddlewareWithAPIKey(validator, apiKeyValidator)
	} else {
		authMiddleware = authclient.NewAuthMiddleware(validator)
	}

	sqlDB, err := sql.Open("pgx", cfg.Postgres.URL)
	if err != nil {
		return nil, fmt.Errorf("sql open for ent: %w", err)
	}
	sqlDB.SetMaxOpenConns(cfg.Postgres.MaxOpenConns)
	sqlDB.SetMaxIdleConns(cfg.Postgres.MaxIdleConns)
	sqlDB.SetConnMaxLifetime(cfg.Postgres.ConnMaxLifetime)
	sqlDB.SetConnMaxIdleTime(1 * time.Minute)
	drv := entsql.OpenDB(dialect.Postgres, sqlDB)
	entClient := ent.NewClient(ent.Driver(drv))
	// Stamp the originating device, browser and IP onto orders, payments, shift sessions and
	// audit entries at create time (clientinfo middleware supplies it per request).
	entClient.Use(audit.TrailHook())

	// readEntClient points a handful of heavy, staleness-tolerant read endpoints (All-Sales
	// list/export today) at a read replica instead of the primary, via cfg.Postgres.ReadOnlyURL
	// (pgbouncer's pos_ro alias in prod — see devops-k8s). Unset (every environment that hasn't
	// been explicitly given the env var, incl. local dev) falls back to entClient itself — zero
	// behavior change. A replica connection failure at startup is logged and swallowed, not
	// fatal: those endpoints just keep using the primary, same as before this existed.
	readEntClient := entClient
	// readSQLDB is the same replica (or primary fallback) as a raw *sql.DB, for the All-Sales
	// totals footer's SQL aggregate (orders.SummaryAggregatesSQL).
	readSQLDB := sqlDB
	if cfg.Postgres.ReadOnlyURL != "" {
		if roClient, roDB, err := newReadOnlyEntClient(cfg.Postgres); err != nil {
			log.Warn("read-replica postgres connection failed — read-heavy endpoints will use the primary", zap.Error(err))
		} else {
			readEntClient = roClient
			readSQLDB = roDB
		}
	}

	// Run versioned migrations only when explicitly enabled.
	// In production, migrations are run by the entrypoint (cmd/migrate) before the server starts —
	// this inline path is a dev/local convenience only. Same WithDropColumn/WithDropIndex flags as
	// cmd/migrate/main.go for dev-parity: without them ent's live diff silently skips any
	// index/column removal a struct change implies (the 2026-07-26 outage this service's
	// cmd/migrate binary was fixed for), and a dev testing locally with RunMigrations=true should
	// see the same drop behavior production's real migrate job does.
	if cfg.Postgres.RunMigrations {
		if err := entClient.Schema.Create(ctx,
			schema.WithDir(migrate.Dir),
			schema.WithDropColumn(true),
			schema.WithDropIndex(true),
		); err != nil {
			return nil, fmt.Errorf("ent schema create: %w", err)
		}
		log.Info("versioned migrations completed")
	}

	subsClient := subscriptions.NewClient(subscriptions.Config{
		ServiceURL:     cfg.Subscriptions.ServiceURL,
		RequestTimeout: cfg.Subscriptions.RequestTimeout,
		APIKey:         cfg.Subscriptions.APIKey,
	}, log.Named("subscriptions.client"))
	subscriptions.SetLiveLimitLookup(subsClient.LiveLimit)

	tenantCache := sharedcache.New(redisClient, log)
	tenantSyncer := tenant.NewSyncer(entClient, cfg.Auth.ServiceURL, tenantCache).WithDB(sqlDB)
	identitySvc := identity.NewService(entClient, tenantSyncer)
	// A plain member of the platform tenant gets no POS role at sign-in (explicit POS roles only).
	identitySvc.SetPlatformTenantID(cfg.Auth.PlatformTenantID)

	// Initialize business services
	orderSvc := ordermodule.NewService(entClient, ordermodule.Config{
		DefaultCurrency: cfg.App.DefaultCurrency,
		OrderPrefix:     cfg.App.OrderPrefix,
	}, log)

	// Per-tenant, numeric-by-default document numbering (order/receipt/return/reversal/repair-job).
	// One SequenceService fans out to every generator + the Settings → Documents config API,
	// mirroring inventory-api's DocumentSequence wiring.
	docSeqSvc := documents.NewSequenceService(entClient)
	orderSvc.WithSequence(docSeqSvc) // online order numbers via the order sequence (offline path unchanged)
	// Same public base URL already used to build the payments-initiate callback URL — reused here
	// to build the durable, unauthenticated receipt-share download link (public_token capability
	// URL) embedded in pos.sale.notification_requested for notifications-service.
	orderSvc.WithPublicAPIBase(cfg.Treasury.PublicBaseURL)
	orderSvc.WithShortLinkBase(cfg.Treasury.ShortLinkBaseURL)
	// A WhatsApp receipt is refused up front (402) when the tenant has no WhatsApp plan or credit,
	// instead of being queued for notifications-api to drop.
	orderSvc.WithMessagingGate(func(ctx context.Context, tenantID uuid.UUID, service string) (bool, bool, string) {
		d := subsClient.MessagingAllowed(ctx, tenantID.String(), service)
		return d.Allowed, d.Known, d.Reason
	})

	// Wire event publisher for POS order lifecycle events (shared-events outbox pattern)
	var outboxPub *eventslib.Publisher
	var eventPub *events.Publisher
	if natsConn != nil {
		eventPub = events.NewPublisher(sqlDB, log)
		orderSvc.SetPublisher(eventPub)

		// Start background outbox publisher
		js, jsErr := natsConn.JetStream()
		if jsErr != nil {
			log.Warn("jetstream init for outbox publisher", zap.Error(jsErr))
		} else {
			pubCfg := eventslib.DefaultPublisherConfig(js, eventPub.OutboxRepo(), log)
			outboxPub = eventslib.NewPublisher(pubCfg)
		}
	}

	// MarketFlow CRM owns customer identity. The resolver links loyalty accounts and client
	// records to CRM contacts when they are created; the reconciler links any saved while the
	// CRM was down.
	crmClient := crm.New(cfg.MarketFlow.ServiceURL, cfg.MarketFlow.APIKey, log)
	customerResolver := customers.NewResolver(entClient, crmClient, log)
	customerReconciler := customers.NewReconciler(customerResolver, sqlDB, log)

	// Treasury S2S client (thin proxy; pos-api delegates all payment processing to treasury-api)
	treasuryClient := treasurymodule.NewClient(cfg.Treasury.ServiceURL, cfg.Treasury.InternalServiceKey, cfg.Treasury.RequestTimeout)

	// Tax resolver: fetches TaxCode definitions from treasury S2S with Redis caching (10-min TTL).
	// Used by orders.Service to compute tax per order line at creation time.
	taxResolver := ordermodule.NewTaxResolver(treasuryClient, redisClient, log)
	orderSvc.SetTaxResolver(taxResolver)

	// Inventory S2S client for stock backflush after order completion
	inventoryAPIURL := os.Getenv("INVENTORY_API_URL")
	if inventoryAPIURL == "" {
		inventoryAPIURL = "http://inventory-api.inventory.svc.cluster.local:4000"
	}
	inventoryClient := inventorymodule.NewClient(inventoryAPIURL, cfg.Treasury.InternalServiceKey, 15*time.Second)

	// Variant children (size, colour) get a server-side metadata.variant snapshot on order lines.
	orderSvc.SetVariantResolver(ordermodule.NewVariantResolver(inventoryClient, redisClient, log))

	// One cached inventory category tree per tenant for KDS routing (a sub-category inherits its
	// section's station), shared by order stamping, ticket/chit routing and the station screen.
	kdsCategorySource := kdsroute.NewSource(func(ctx context.Context, tenantID uuid.UUID) ([]kdsroute.Category, error) {
		cats, err := inventoryClient.ListCategories(ctx, tenantID.String())
		if err != nil {
			return nil, err
		}
		out := make([]kdsroute.Category, len(cats))
		for i, c := range cats {
			out[i] = kdsroute.Category{ID: c.ID, Name: c.Name, ParentID: c.ParentID, IsActive: c.IsActive}
		}
		return out, nil
	}, log)
	orderSvc.SetKDSCategorySource(kdsCategorySource)

	paymentSvc := paymentmodule.NewService(entClient, orderSvc, cfg.App.DefaultCurrency, log)
	paymentSvc.SetTreasuryClient(treasuryClient)
	paymentSvc.SetCustomerResolver(customerResolver)
	paymentSvc.SetReceiptLink(orderSvc.ReceiptLink)
	if pub := orderSvc.GetPublisher(); pub != nil {
		paymentSvc.SetPublisher(pub)
	}
	promoSvc := promommodule.NewService(entClient, log)
	// Auto-apply scope-enforced happy-hour / negotiated-meal discounts at checkout, and audit
	// the applied promo (decoupled hooks into the orders service; app.go adapts the line types).
	orderSvc.SetHappyHourEvaluator(
		func(ctx context.Context, tenantID, outletID uuid.UUID, lines []ordermodule.TimedOrderLine) ordermodule.HappyHourOutcome {
			dls := make([]promommodule.TimedDiscountLine, 0, len(lines))
			for _, l := range lines {
				dls = append(dls, promommodule.TimedDiscountLine{
					DiscountLine: promommodule.DiscountLine{
						SKU: l.SKU, Category: l.Category, Total: decimal.NewFromFloat(l.TotalPrice),
						Quantity: l.Quantity, UnitPrice: decimal.NewFromFloat(l.UnitPrice),
					},
					AddedAt: l.AddedAt,
				})
			}
			r := promoSvc.EvaluateTimedOrderDiscounts(ctx, tenantID, outletID, dls)
			bySKU := make(map[string]ordermodule.HappyHourLine, len(r.PerSKU))
			for sku, ld := range r.PerSKU {
				bySKU[sku] = ordermodule.HappyHourLine{
					Amount:  ld.Amount.InexactFloat64(),
					FreeQty: ld.FreeQty,
					Type:    ld.Type,
					Label:   ld.Label,
				}
			}
			return ordermodule.HappyHourOutcome{
				PromoID:              r.PromoID,
				PromoName:            r.PromoName,
				Discount:             r.Discount,
				BySKU:                bySKU,
				ContributingPromoIDs: r.ContributingPromoIDs,
				PerPromoAmount:       r.PerPromoAmount,
			}
		},
		promoSvc.RecordApplication,
	)

	// Centralized audit trail for sensitive/fraud-relevant actions.
	auditSvc := audit.NewService(entClient, log)
	// Per-till cashier limits and the approval ladder (C32). The defaults live in tenantconfig;
	// every one is off until a company or the platform changes it.
	approvalSvc := approvals.NewService(entClient, log, auditSvc)
	// Close-of-day deposit instruction and variance reasons from treasury (C10, C6). A close waits
	// at most a few seconds (retries included) and goes ahead without them on any failure.
	cashControlClient := cashcontrol.NewClient(cfg.Treasury.ServiceURL, cfg.Treasury.InternalServiceKey, 6*time.Second, log)

	// Create HTTP handlers
	orderHandler := handlers.NewPOSOrderHandler(log, entClient, orderSvc, subsClient)
	orderHandler.SetAuditService(auditSvc)
	orderHandler.SetApprovalService(approvalSvc)
	// Line-edit price corrections can optionally propagate to the inventory catalog.
	orderHandler.SetInventoryClient(inventoryClient)
	// Only used to confirm actual fiscal status before a void-refusal message mentions KRA eTIMS.
	orderHandler.SetTreasuryClient(treasuryClient)
	// Lets a total-reducing line void/edit recheck payment completion (see orders.go's
	// paymentSvc field doc for the incident this fixes).
	orderHandler.SetPaymentService(paymentSvc)
	// All-Sales list routed to a read replica when configured — see readEntClient above.
	orderHandler.SetReadClient(readEntClient)
	// The All-Sales totals footer is one SQL aggregate (orders.SummaryAggregatesSQL) on the same
	// replica, or the primary when no replica is configured.
	orderHandler.SetSummaryDB(readSQLDB)
	// Enforces Promotion.usage_limit/max_units_per_customer when an order carries a promotion_id.
	orderHandler.SetPromotionsService(promoSvc)
	catalogHandler := handlers.NewCatalogHandler(log, entClient)
	catalogHandler.SetRedisClient(redisClient)
	tableHandler := handlers.NewTableHandler(log, entClient)
	if pub := orderSvc.GetPublisher(); pub != nil {
		tableHandler.SetPublisher(pub)
	}
	tenderHandler := handlers.NewTenderHandler(log, entClient)
	paymentHandler := handlers.NewPaymentHandler(log, paymentSvc, treasuryClient, cfg.Treasury.PublicBaseURL, entClient)
	var drawerPublisher *events.Publisher
	if pub := orderSvc.GetPublisher(); pub != nil {
		drawerPublisher = pub
	}
	drawerHandler := handlers.NewDrawerHandler(log, entClient, drawerPublisher)
	drawerHandler.SetAuditService(auditSvc)
	drawerHandler.SetApprovalService(approvalSvc)
	drawerHandler.SetCashControl(cashControlClient)
	barTabHandler := handlers.NewBarTabHandler(log, entClient)
	promotionHandler := handlers.NewPromotionHandler(log, entClient, promoSvc)
	// Storefront-banner feature gate (subscriptions.FeatureStorefrontBanner) — enforced inline
	// at the point of write/read in the promotions handlers, not a route-group middleware.
	promotionHandler.SetSubscriptionsClient(subsClient)

	// Hotel, KDS and device session handlers
	var hotelEventPub *events.Publisher
	if pub := orderSvc.GetPublisher(); pub != nil {
		hotelEventPub = pub
	}
	hotelHandler := handlers.NewHotelHandler(log, entClient, hotelEventPub)
	hotelHandler.SetTreasuryClient(treasuryClient)
	hotelHandler.SetInventoryClient(inventoryClient)
	hotelHandler.SetSubscriptionsClient(subsClient)
	hotelHandler.SetCustomerResolver(customerResolver)
	kdsHandler := handlers.NewKDSHandler(log, entClient)
	kdsHandler.SetKDSCategorySource(kdsCategorySource)
	kdsHandler.SetSummaryDB(readSQLDB)
	kdsHandler.Hub().SetRelay(relay)
	kdsHub := kdsHandler.Hub()
	deviceHandler := handlers.NewDeviceHandler(log, entClient)
	deviceHandler.SetCashControl(cashControlClient)
	if pub := orderSvc.GetPublisher(); pub != nil {
		deviceHandler.SetPublisher(pub)
	}
	notificationsHandler := handlers.NewNotificationsHandler(log, entClient)
	// Cross-pod relay: with multiple pos-api replicas, the pod that consumes an inventory/treasury
	// event (or handles the triggering HTTP request) is rarely the same pod a given terminal's
	// WebSocket is connected to. Without this, catalog_changed/eTIMS-block/treasury-balance pushes
	// only reached terminals lucky enough to share a pod with the event (see notifications.Hub).
	notifHub := notificationsHandler.Hub()
	notifHub.SetRelay(relay)
	// A sale posted, changed or paid on one device shows on the others at once.
	entClient.POSOrder.Use(notifmodule.NewOrderChanges(notifHub, log).Hook())
	// Push the eTIMS fiscal block to the selling cashier's terminal the instant a sale is signed
	// (sync checkout sign OR async treasury.etims.invoice_transmitted), so the receipt's KRA TIMS
	// details appear via WebSocket push instead of the terminal polling the receipt endpoint.
	paymentSvc.SetNotifHub(notificationsHandler.Hub())
	// Wire the shared notification hub so KDS can push real-time alerts to floor staff.
	kdsHandler.SetNotifHub(notificationsHandler.Hub())
	queueHandler := handlers.NewQueueHandler(log, entClient)

	// Terminal PIN auth. Outside local/dev the service refuses to start without a dedicated
	// TERMINAL_JWT_SECRET, because every service holds INTERNAL_SERVICE_KEY.
	terminalJWTSecret, err := resolveTerminalJWTSecret(log, cfg.App.Env, cfg.Auth.TerminalJWTSecret,
		cfg.Auth.APIKey, cfg.Treasury.InternalServiceKey)
	if err != nil {
		return nil, err
	}
	pinAuthHandler := handlers.NewPINAuthHandler(log, entClient, terminalJWTSecret, subsClient, cfg.Auth.ServiceURL, cfg.Auth.APIKey)
	pinAuthHandler.SetAuditService(auditSvc)
	pinAuthHandler.SetPlatformRepairPINHash(cfg.Auth.PlatformRepairPINHash)
	pinAuthHandler.SetPlatformTenantID(cfg.Auth.PlatformTenantID)
	// Order handler verifies manager step-up approval tokens with the same secret.
	orderHandler.SetTerminalSecret(terminalJWTSecret)
	// Payment handler verifies manager approval (step-up token or one-time code) for the
	// Complimentary/no-charge tender, and audits who approved it.
	paymentHandler.SetTerminalSecret(terminalJWTSecret)
	paymentHandler.SetAuditService(auditSvc)
	paymentHandler.SetApprovalService(approvalSvc)
	publicOutletHandler := handlers.NewPublicOutletHandler(log, entClient)

	// Retail module: layaway plans, weighing scale, purchase orders proxy
	// Staff fund-from-salary (premium): pos→erp S2S client + provisioner/settler.
	erpClient := erp.NewClient(cfg.ERP.ServiceURL, cfg.ERP.APIKey, cfg.ERP.RequestTimeout, log)
	deviceHandler.SetTillChecker(erpClient)
	deviceHandler.SetAuditService(auditSvc)
	staffCreditSvc := staffcredit.NewService(entClient, erpClient, eventPub, subsClient, log)
	// Staff purchases that failed to reach erp are re-sent with backoff, then alerted on.
	var staffAlerts staffcredit.AlertPublisher
	if eventPub != nil {
		staffAlerts = eventPub
	}
	staffPurchaseRetry := staffcredit.NewRetryJob(entClient, erpClient, staffAlerts, log)
	paymentSvc.SetStaffCredit(staffCreditSvc) // staff credit sales route the debt to ERP payroll
	layawayHandler := handlers.NewLayawayHandler(log, entClient).WithStaffCredit(staffCreditSvc).WithFinalizer(paymentSvc).WithTreasuryClient(treasuryClient).
		// Branding + platform-owner footer for the printable layaway deposit/instalment slips.
		WithBranding(tenantCache, cfg.Auth.ServiceURL)
	scaleHandler := handlers.NewScaleHandler(log, entClient)

	appointmentHandler := handlers.NewAppointmentHandler(log, entClient)
	commissionHandler := handlers.NewCommissionHandler(log, entClient)
	staffScheduleHandler := handlers.NewStaffScheduleHandler(log, entClient)
	shiftOverrideHandler := handlers.NewStaffShiftOverrideHandler(log, entClient)
	leaveRequestHandler := handlers.NewLeaveRequestHandler(log, entClient)
	shiftRotationHandler := handlers.NewShiftRotationHandler(log, entClient)
	payrollHandler := handlers.NewPayrollHandler(log, entClient, treasuryClient)

	// Loyalty programs (Sprint 10)
	loyaltyHandler := handlers.NewLoyaltyHandler(log, entClient, customerResolver)
	loyaltyHandler.SetSettlement(paymentSvc)
	if pub := orderSvc.GetPublisher(); pub != nil {
		loyaltyHandler.SetPublisher(pub)
	}

	// Reports & Analytics (Sprint 11)
	reportsHandler := handlers.NewReportsHandler(log, entClient)
	reportsHandler.SetCache(sharedcache.New(redisClient, log))
	// Wire the inventory S2S client so register-details can group products sold by brand.
	reportsHandler.SetInventoryClient(inventoryClient)
	reportsHandler.SetSalesTargets(treasuryClient)

	// Branded, printable report documents (PDF/CSV) — reuses the report ent queries + tenant
	// branding cache, mirroring ReceiptHandler wiring.
	reportPDFHandler := handlers.NewReportPDFHandler(log, entClient, tenantCache, cfg.Auth.ServiceURL)
	// All-Sales export routed to a read replica when configured — see readEntClient above.
	reportPDFHandler.SetReadClient(readEntClient)

	// Webhook subscriptions (Sprint 12)
	webhookHandler := handlers.NewWebhookHandler(log, entClient)

	// Ordering-backend S2S client — used to DELEGATE delivery rider assignment to the
	// canonical admin endpoint (ordering-backend owns the order + rider-assignment flow).
	orderingS2SClient := orderingclient.NewClient(cfg.Ordering.ServiceURL, cfg.Ordering.APIKey, cfg.Ordering.RequestTimeout, log)

	// Online ordering pickup status + WS-D rider assignment (Sprint 13)
	onlineOrderHandler := handlers.NewOnlineOrderHandler(log, entClient)
	if pub := orderSvc.GetPublisher(); pub != nil {
		onlineOrderHandler.SetPublisher(pub)
	}
	// Wire WS-D deps: ordering S2S client (assign-rider delegation for ONLINE orders) + logistics
	// base URL/key (available-riders proxy) + logistics dispatch client (direct create-task/assign
	// for POS-NATIVE delivery orders). All use the shared INTERNAL_SERVICE_KEY.
	logisticsDispatch := logisticsclient.NewClient(cfg.Logistics.ServiceURL, cfg.Logistics.APIKey, cfg.Logistics.RequestTimeout)
	onlineOrderHandler.SetRiderDeps(orderingS2SClient, logisticsDispatch, cfg.Logistics.ServiceURL, cfg.Logistics.APIKey)
	// Item changes on online orders are made in ordering, with the same approval as removing a line.
	orderHandler.SetOrderingClient(orderingS2SClient)
	if logisticsDispatch.Enabled() {
		// Till deliveries are priced by logistics' delivery areas (same quote as online checkout).
		orderHandler.SetDeliveryQuoter(logisticsDispatch)
	}
	// Accepting a held online order releases it to the kitchen through the order service.
	onlineOrderHandler.SetOrderReleaser(orderSvc)

	// Platform admin: service configuration CRUD
	serviceConfigHandler := handlers.NewServiceConfigHandler(entClient, log)

	// Tenant/outlet POS settings (receipt, printer, module toggles, outlet switch)
	serviceSettingsHandler := handlers.NewServiceSettingsHandler(log, entClient)

	// Shared platform object storage (httpware/objectstore): screensavers and job attachments
	// (public), damage evidence and found-item photos (private, signed links). Local development
	// (no OBJECT_STORAGE_*) keeps files under MEDIA_ROOT, served at /media with signed links.
	handlers.RegisterMediaTypes()
	mediaStore, err := objectstore.New("pos", objectstore.FromEnv(),
		objectstore.WithLocalSigner(httpware.NewMediaSigner(cfg.Treasury.InternalServiceKey, 0)))
	if err != nil {
		return nil, fmt.Errorf("object storage: %w", err)
	}
	screensaverMediaHandler := handlers.NewScreensaverMediaHandler(log, serviceSettingsHandler, mediaStore)
	hotelHandler.SetMediaStore(mediaStore)
	orderHandler.SetMediaStore(mediaStore)

	// ERP: daily closings + returns
	closingHandler := handlers.NewDailyClosingHandler(log, entClient)
	closingHandler.SetCashControl(cashControlClient)
	var returnEventPub *events.Publisher
	if pub := orderSvc.GetPublisher(); pub != nil {
		returnEventPub = pub
	}
	returnsSvc := returns.NewService(log, entClient, treasuryClient, returnEventPub)
	returnsSvc.SetAuditService(auditSvc)
	returnsSvc.WithSequence(docSeqSvc) // pos_return numbers via the document sequence
	// Exchange fulfilment creates the replacement order through the normal sale pipeline.
	returnsSvc.SetOrderService(orderSvc)
	// A replacement paid in full by the exchange credit completes like a till payment.
	returnsSvc.SetOrderCompletion(paymentSvc)
	// Branding + platform-owner footer for the printable refund receipt.
	returnHandler := handlers.NewReturnHandler(log, entClient, returnsSvc).WithBranding(tenantCache, cfg.Auth.ServiceURL)
	returnHandler.SetApprovalService(approvalSvc)
	// Transaction reversals (platform-owner data-repair tool): orchestrates pos totals,
	// inventory consumption reversal, treasury GL and eTIMS credit note per reversal.
	reversalSvc := reversals.NewService(log, entClient, orderSvc, treasuryClient, inventoryClient)
	reversalSvc.SetAuditService(auditSvc)
	reversalSvc.WithSequence(docSeqSvc) // pos_reversal numbers via the document sequence
	reversalHandler := handlers.NewReversalHandler(log, reversalSvc)
	// Tenant-admin Delete-Sale ("shred") tool — built on the SAME reversal engine (reversalSvc)
	// for the fiscalised branch; the non-fiscalised branch additionally hard-deletes the treasury
	// ledger and pos-api's own rows. See internal/modules/saledelete.
	saleDeleteSvc := saledelete.NewService(log, entClient, reversalSvc, treasuryClient, inventoryClient)
	saleDeleteSvc.SetAuditService(auditSvc)
	saleDeleteHandler := handlers.NewSaleDeleteHandler(log, saleDeleteSvc)
	// Tenant-admin Edit-Sale tool. See internal/modules/saleedit: the centralized Edit
	// orchestrator branches non-fiscalized (true in-place, both reduce and increase) vs
	// fiscalized (return+credit-note for reductions, the existing linked-addendum-order
	// pattern for increases) — reuses reversalSvc/returnsSvc/orderSvc, no duplicate logic.
	saleEditSvc := saleedit.NewService(log, entClient, reversalSvc)
	saleEditSvc.SetAuditService(auditSvc)
	saleEditSvc.SetTreasuryClient(treasuryClient)
	saleEditSvc.SetInventoryClient(inventoryClient)
	saleEditSvc.SetOrderService(orderSvc)
	saleEditSvc.SetReturnsService(returnsSvc)
	saleEditHandler := handlers.NewSaleEditHandler(log, saleEditSvc)
	receiptHandler := handlers.NewReceiptHandler(log, entClient, tenantCache, cfg.Auth.ServiceURL)
	// KRA PIN header line on receipts — resolved from the treasury tax profile, printed
	// ONLY for eTIMS-activated tenants (FiscalPin returns "" otherwise). Fallback for sales
	// whose transmitted fiscal identity hasn't landed on the order yet.
	receiptHandler.SetFiscalPinResolver(taxResolver.FiscalPin)
	// Fiscal-identity backfill: pull the KRA TIMS details from treasury when the
	// etims.invoice_transmitted event was missed, before a receipt renders.
	receiptHandler.SetTreasuryClient(treasuryClient)
	receiptHandler.SetAuditService(auditSvc)
	// Customer account-balance line: key the lookup on the SAME CRM contact a credit sale/return
	// would resolve to, so the receipt reads the identical treasury CustomerBalance row.
	receiptHandler.SetCrmContactResolver(paymentSvc.ResolveCrmContactID)
	// Branded, printable customer menu document (public/tokenless — QR target). Reuses the
	// catalog assembly + tenant branding cache, mirroring ReceiptHandler wiring.
	menuHandler := handlers.NewMenuHandler(log, entClient, tenantCache, cfg.Auth.ServiceURL, catalogHandler)

	// Initialize RBAC
	rbacRepo := rbacmodule.NewEntRepository(entClient)
	rbacSvc := rbacmodule.NewService(rbacRepo, log)
	rbacSvc.SetPlatformTenantID(cfg.Auth.PlatformTenantID)
	rbacHandler := handlers.NewRBACHandler(log, rbacSvc, rbacRepo)
	// The role catalogue goes to auth-api at start (Run) and again after a custom role changes.
	roleSync := newRoleSync(cfg.Auth.ServiceURL, cfg.Auth.APIKey, entClient, log)
	rbacHandler.SetRoleSync(roleSync)
	// Credit sale (sell on account) is gated in-handler on pos.orders.manage (same as approving sale
	// returns) because the tender is in the request body, not the route.
	paymentHandler.SetRBAC(rbacSvc)
	// Cost price is only serialized to callers with pos.catalog.view_cost (manager/admin).
	catalogHandler.SetRBAC(rbacSvc)
	// Per-cashier sales visibility (pos.orders.view_own) needs the RBAC fallback on order reads.
	orderHandler.SetRBAC(rbacSvc)
	// The All-Sales export applies the same per-cashier scoping as the order list.
	reportPDFHandler.SetRBAC(rbacSvc)
	// Dashboard KPI summary applies the same per-cashier scoping as the order list/export.
	reportsHandler.SetRBAC(rbacSvc)

	// Year in Review: computed from the sales on request (read replica when configured) and
	// kept in Redis; no snapshot table and no job. MarketFlow reads a customer's year and the
	// business's year over S2S.
	recapSvc := yearrecap.NewService(yearrecap.NewStore(readSQLDB), yearrecap.NewEntAccountResolver(entClient),
		yearrecap.NewEntSettingsStore(entClient, log), sharedcache.New(redisClient, log), log,
		yearrecap.Options{WaitBudget: cfg.Recap.WaitBudget, ComputeBudget: cfg.Recap.ComputeBudget, MaxConcurrent: cfg.Recap.MaxConcurrent})
	recapHandler := handlers.NewRecapHandler(log, recapSvc, rbacSvc)
	reportsHandler.SetRecapS2S(handlers.RecapS2SRoutes{Customer: recapHandler.S2SCustomer, Business: recapHandler.S2SBusiness})

	// Wire RBAC service into identity for JIT role assignment from JWT claims
	identitySvc.SetRBACService(rbacSvc)

	// Subscribe to auth-service user events for proactive user sync
	authEventHandler := identity.NewAuthEventHandler(entClient, identitySvc, log)
	if natsConn != nil {
		if err := authEventHandler.SubscribeToAuthEvents(natsConn); err != nil {
			log.Warn("app: failed to subscribe to auth user events", zap.Error(err))
		}
	}

	// Subscribe to auth.outlet.* NATS events — keeps local outlet mirror in sync
	authOutletHandler := identity.NewAuthOutletEventHandler(entClient, tenantSyncer, log)
	if natsConn != nil {
		if err := authOutletHandler.SubscribeToOutletEvents(natsConn); err != nil {
			log.Warn("app: failed to subscribe to auth outlet events", zap.Error(err))
		}
	}

	// Subscribe to auth.tenant.updated: an auth slug rename moves the tenant row and its outlets.
	authTenantHandler := identity.NewAuthTenantEventHandler(tenantSyncer, log)
	if natsConn != nil {
		if err := authTenantHandler.SubscribeToTenantEvents(natsConn); err != nil {
			log.Warn("app: failed to subscribe to auth tenant events", zap.Error(err))
		}
	}

	// Subscribe to ordering.order.confirmed — the SINGLE online-order ingestion path for
	// BOTH pickup (click-and-collect) and delivery. Idempotent via OrderLink; creates the
	// POSOrder + lines + OrderLink and routes KDS tickets to the correct stations.
	confirmedConsumer := ordermodule.NewConfirmedOrderConsumer(entClient, orderSvc, log)
	confirmedConsumer.SetOrdering(orderingS2SClient)
	if natsConn != nil {
		if eventPub := orderSvc.GetPublisher(); eventPub != nil {
			confirmedConsumer.SetPublisher(eventPub)
		}
		if err := confirmedConsumer.SubscribeToConfirmedOrders(natsConn); err != nil {
			log.Warn("app: failed to subscribe to ordering.order.confirmed events", zap.Error(err))
		}
		// Items swapped after ordering: the bill, the kitchen and the balance follow ordering.
		if err := confirmedConsumer.SubscribeToItemChanges(natsConn); err != nil {
			log.Warn("app: failed to subscribe to online item changes", zap.Error(err))
		}
	}

	// ordering.order.for_pickup is NOT consumed here: ordering publishes it when a pickup order
	// is ready (it drives the customer's "ready for pickup" message), long after the confirmed
	// consumer above created the POS record. Ingesting it again created a stripped duplicate
	// order (no tax, dine-in subtype, no tickets) whenever the confirmed ingestion had failed.

	// Wire KDS hub into order service and ordering subscriber so new tickets
	// broadcast immediately to connected KDS WebSocket clients.
	orderSvc.SetKDSHub(kdsHandler.Hub())

	// Subscribe to ordering.order.status.changed to create/update KDS tickets (Sprint 13)
	// consumerFeatureGate restricts cross-service data sync (KDS, stock availability,
	// treasury/eTIMS) to tenants entitled to the corresponding feature, mirroring the
	// HTTP-layer gating contract. Cached per tenant; fails open on subscriptions-api outage.
	consumerFeatureGate := func(ctx context.Context, tenantID, feature string) bool {
		return subsClient.ConsumerHasFeature(ctx, tenantID, feature)
	}

	kdsOrderingSubscriber := ordermodule.NewKDSOrderingSubscriber(entClient, log)
	kdsOrderingSubscriber.SetKDSHub(kdsHandler.Hub())
	kdsOrderingSubscriber.SetOrderService(orderSvc)
	kdsOrderingSubscriber.SetFeatureGate(consumerFeatureGate)
	if natsConn != nil {
		if eventPub := orderSvc.GetPublisher(); eventPub != nil {
			kdsOrderingSubscriber.SetPublisher(eventPub)
		}
		if err := kdsOrderingSubscriber.SubscribeToOrderingEvents(natsConn); err != nil {
			log.Warn("app: failed to subscribe to ordering status events for KDS", zap.Error(err))
		}
		// Online orders cancelled outside the outlet (customer, admin, payment timeout) void the
		// POS record and its KDS tickets so the kitchen stops.
		if err := kdsOrderingSubscriber.SubscribeToOnlineCancellations(natsConn); err != nil {
			log.Warn("app: failed to subscribe to online order cancellations", zap.Error(err))
		}
		// Till delivery orders dispatched straight to logistics follow the rider's progress here
		// (online deliveries follow ordering's lifecycle events above).
		if err := ordermodule.NewLogisticsDeliverySubscriber(entClient, orderSvc, log).Subscribe(natsConn); err != nil {
			log.Warn("app: failed to subscribe to logistics task events", zap.Error(err))
		}
	}

	// Subscribe to treasury events: payment.success/failed → complete/fail local payment; etims → store invoice data
	treasurySubscriber := paymentmodule.NewTreasurySubscriber(entClient, paymentSvc, log)
	treasurySubscriber.SetFeatureGate(consumerFeatureGate)
	if natsConn != nil {
		if err := treasurySubscriber.SubscribeToTreasuryEvents(natsConn); err != nil {
			log.Warn("app: failed to subscribe to treasury events", zap.Error(err))
		}
	}

	// Invalidate cached treasury tax rates immediately when treasury changes a tax code,
	// instead of waiting for the 10-minute Redis TTL owned by the TaxResolver.
	taxSubscriber := ordermodule.NewTaxSubscriber(entClient, taxResolver, log)
	if natsConn != nil {
		if err := taxSubscriber.SubscribeToTaxEvents(natsConn); err != nil {
			log.Warn("app: failed to subscribe to treasury tax events", zap.Error(err))
		}
	}

	// Subscribe to inventory events for catalog projection sync + initial sync
	inventoryEventHandler := catalogmodule.NewInventoryEventHandler(entClient, sqlDB, redisClient, log)
	// Push a catalog-changed signal to every terminal on the tenant the instant inventory changes,
	// so they refresh via WS instead of waiting on the ~45s catalog-version poll.
	inventoryEventHandler.SetNotifHub(notificationsHandler.Hub())
	if natsConn != nil {
		if err := inventoryEventHandler.SubscribeToInventoryEvents(natsConn); err != nil {
			log.Warn("app: failed to subscribe to inventory events for catalog sync", zap.Error(err))
		}
	}

	// Invalidate tenant branding cache when subscription changes so new plan
	// is reflected in subsequent JWT-enriched responses without a restart.
	if natsConn != nil {
		subCacheSub := subscriptions.NewCacheSubscriber(redisClient, log)
		subCacheSub.SetNotifHub(notifHub)
		if err := subCacheSub.Start(natsConn); err != nil {
			log.Warn("app: failed to start subscription cache subscriber", zap.Error(err))
		}
	}

	// Subscribe to pos.sale.finalized: auto-earn loyalty points + create commission records + ERP pass-through
	if natsConn != nil {
		saleFinalizedSub := subscriptions.NewSaleFinalizedSubscriber(entClient, log, orderSvc.GetPublisher())
		if err := saleFinalizedSub.Start(natsConn); err != nil {
			log.Warn("app: failed to start sale.finalized subscriber", zap.Error(err))
		}
	}

	// Subscribe to inventory.stock.low → re-publish as pos.alert.stock_low for notifications-service
	if natsConn != nil {
		if eventPub := orderSvc.GetPublisher(); eventPub != nil {
			stockSub := events.NewStockSubscriber(eventPub, entClient, log)
			stockSub.SetFeatureGate(consumerFeatureGate)
			if err := stockSub.Subscribe(natsConn); err != nil {
				log.Warn("app: failed to subscribe to inventory.stock.low", zap.Error(err))
			}
		}
	}

	// Subscribe to inventory.return.restocked → record on each completed return whether (and to
	// which warehouse) inventory put its goods back, shown on the return detail page.
	if natsConn != nil {
		if err := returnsSvc.SubscribeRestockOutcomes(natsConn); err != nil {
			log.Warn("app: failed to subscribe to inventory.return.restocked", zap.Error(err))
		}
	}

	// Subscribe to erp.staff_purchase.recovered/reversed → pay down the staff layaway/credit as ERP
	// payroll recovers the debt (staff fund-from-salary settlement loop).
	if natsConn != nil {
		erpStaffSub := events.NewERPStaffPurchaseSubscriber(staffCreditSvc, log)
		if err := erpStaffSub.Subscribe(natsConn); err != nil {
			log.Warn("app: failed to subscribe to erp staff-purchase settlement events", zap.Error(err))
		}
	}

	// Subscribe to tenant.purge → IRREVERSIBLY delete all of a tenant's pos-api data when the
	// platform owner confirms a dormancy purge (subscriptions-api emits aggregate_type="tenant",
	// event_type="purge"). Guarded: only a confirmed dormancy purge with a valid tenant_id runs.
	if natsConn != nil {
		tenantPurgeSub := events.NewTenantPurgeSubscriber(sqlDB, log)
		if err := tenantPurgeSub.Subscribe(natsConn); err != nil {
			log.Warn("app: failed to subscribe to tenant.purge events", zap.Error(err))
		}
	}

	// Subscribe to crm.contact.merged → repoint pos-api's own crm_contact_id-bearing rows
	// (client_records, loyalty_accounts, appointments, bookings, room guests) when marketflow
	// folds a duplicate CRM contact into a survivor.
	if natsConn != nil {
		crmMergeSub := events.NewCRMContactMergedSubscriber(sqlDB, log)
		if err := crmMergeSub.Subscribe(natsConn); err != nil {
			log.Warn("app: failed to subscribe to crm.contact.merged events", zap.Error(err))
		}
	}

	// Subscribe to crm.contact.updated and crm.contact.deleted → refresh the name/phone/email
	// snapshot kept on linked records, or clear the link of a deleted contact (points are kept).
	if natsConn != nil {
		crmUpdateSub := events.NewCRMContactUpdatedSubscriber(customerResolver, log)
		if err := crmUpdateSub.Subscribe(natsConn); err != nil {
			log.Warn("app: failed to subscribe to crm.contact.updated events", zap.Error(err))
		}
	}

	// Webhook dispatcher: fan-out pos.> NATS events to matching webhook subscriptions with HTTP delivery + backoff
	if natsConn != nil {
		webhookDispatcher := webhookspkg.NewDispatcher(entClient, log)
		if err := webhookDispatcher.Start(natsConn); err != nil {
			log.Warn("app: failed to start webhook dispatcher", zap.Error(err))
		}
	}

	webhookWorker := webhookmodule.NewDeliveryWorker(entClient, log)
	shiftAutoEndWorker := shiftsmodule.NewAutoEndWorker(entClient, log)
	saleFinalizedReconciler := paymentmodule.NewSaleFinalizedReconciler(paymentSvc, log)
	treasuryIntentReconciler := paymentmodule.NewTreasuryIntentReconciler(paymentSvc, log)
	// Primary defense for "a real payment never reflected in treasury" — retries a
	// credit-settlement's treasury sync within minutes of a failure. See
	// payments/credit_settlement_reconciler.go's doc comment.
	creditSettlementSyncReconciler := paymentmodule.NewCreditSettlementSyncReconciler(paymentSvc, log)
	// Fleet-wide POS-vs-treasury AR drift safety net — see payments/ar_drift_audit.go's doc
	// comment for why this exists (every fix in this bug family closes one mechanism; nothing
	// was watching for the next one). Last-resort/periodic, NOT the primary defense — the
	// reconciler above is.
	arDriftAudit := paymentmodule.NewARDriftAuditScheduler(log, paymentSvc)
	var layawayReminder *scheduler.LayawayReminderScheduler
	if eventPub := orderSvc.GetPublisher(); eventPub != nil {
		layawayReminder = scheduler.NewLayawayReminderScheduler(log, entClient, eventPub)
	}
	// Incremental per-night room billing for the per_day_split booking policy — see the
	// scheduler's own doc comment for why CheckIn only posts the first night up front.
	roomNightlyBilling := scheduler.NewRoomNightlyBillingScheduler(log, entClient)
	var damageReportReminder *scheduler.DamageReportReminderScheduler
	if eventPub := orderSvc.GetPublisher(); eventPub != nil {
		damageReportReminder = scheduler.NewDamageReportReminderScheduler(log, entClient, eventPub)
	}

	// Wire publisher into KDS handler for waiter notification event publishing
	if pub := orderSvc.GetPublisher(); pub != nil {
		kdsHandler.SetPublisher(pub)
	}

	billSplitHandler := handlers.NewBillSplitHandler(log.Named("bill-splits"), entClient)
	resourceHandler := handlers.NewResourceHandler(log, entClient)
	commissionRuleHandler := handlers.NewCommissionRuleHandler(log, entClient)
	packageHandler := handlers.NewPackageHandler(log, entClient)
	clientHandler := handlers.NewClientHandler(log, entClient)
	clientHandler.SetCustomerResolver(customerResolver)
	clientHandler.SetTreasuryClient(treasuryClient)
	channelHandler := handlers.NewChannelHandler(log, entClient)
	printHandler := handlers.NewPrintHandler(log, entClient)

	// Background print queue (AccuPOS model): orders/payments enqueue kitchen/bar/bill/receipt
	// jobs; the on-site Local Print Agent polls, claims and prints them. Postgres row locks
	// (FOR UPDATE SKIP LOCKED) keep claims multi-replica-safe.
	printQueue := printing.NewQueue(entClient, log.Named("print-queue"), true)
	// Real-time agent wake-up hub (push-with-poll-fallback): Enqueue nudges connected agents so a
	// job is claimed in ms instead of on the next poll; Redis relays the nudge across replicas (the
	// enqueue and the agent socket can live on different pods). Agents without a socket keep polling.
	printHub := printing.NewHub(log)
	printHub.SetRelay(relay)
	printQueue.SetHub(printHub)
	orderSvc.SetPrintQueue(printQueue)
	paymentSvc.SetPrintQueue(printQueue)
	printJobsHandler := handlers.NewPrintJobsHandler(log.Named("print-jobs"), entClient, printQueue)
	printAgentAPIHandler := handlers.NewPrintAgentAPIHandler(log.Named("print-agent-api"), printQueue)
	printAgentAPIHandler.SetHub(printHub)
	staffAdminHandler := handlers.NewStaffHandler(log.Named("staff-admin"), entClient, cfg.Auth.ServiceURL, cfg.Treasury.InternalServiceKey)
	// Repair / job-card module (device repair lifecycle: intake -> ... -> settled via POS)
	repairHandler := handlers.NewRepairHandler(log, entClient)
	repairHandler.WithSequence(docSeqSvc)         // repair_job numbers via the document sequence
	repairHandler.WithCustomers(customerResolver) // intake customers link to the CRM contact

	// Settings → Documents: per-tenant document-numbering config API (numeric by default).
	docSequenceHandler := handlers.NewDocumentSequenceHandler(log, docSeqSvc)

	// Tenant backups are made from the SSO client area (auth-api collects this service's
	// /api/v1/s2s/tenant-export); the platform pg_dumpall covers disaster recovery.

	// One-time recovery tool: fleet-wide recipe-COGS backfill (platform-owner only).
	recipeCOGSBackfillHandler := handlers.NewRecipeCOGSBackfillHandler(entClient, inventoryClient, treasuryClient, log)
	// One-time recovery tool: catalog-cost cache reconciliation (platform-owner only) — closes the
	// gross-profit cost-cache gap the same incident (ef9e882, 2026-08-10) left behind; see
	// pos_catalog_cost_backfill.go's doc comment.
	catalogCostBackfillHandler := handlers.NewCatalogCostBackfillHandler(entClient, inventoryClient, sqlDB, log)
	// One-off tool: merge duplicate loyalty accounts of the same phone number (platform-owner
	// only, dry run by default). See internal/modules/customers/merge.go.
	loyaltyMergeHandler := handlers.NewLoyaltyMergeHandler(entClient, log)
	// Platform-owner-only tool to schedule/cancel a tenant's maintenance window (product name:
	// Repair Mode) — see internal/http/middleware/maintenance.go for the gate it feeds.
	maintenanceWindowHandler := handlers.NewMaintenanceWindowHandler(entClient, log)

	chiRouter := router.New(log, healthHandler, authMiddleware, entClient, identitySvc, orderHandler, catalogHandler, tableHandler, tenderHandler, paymentHandler, drawerHandler, barTabHandler, promotionHandler, rbacHandler, rbacSvc, hotelHandler, kdsHandler, deviceHandler, pinAuthHandler, publicOutletHandler, closingHandler, returnHandler, reversalHandler, saleDeleteHandler, saleEditHandler, receiptHandler, menuHandler, layawayHandler, scaleHandler, appointmentHandler, commissionHandler, staffScheduleHandler, shiftOverrideHandler, leaveRequestHandler, shiftRotationHandler, loyaltyHandler, reportsHandler, reportPDFHandler, webhookHandler, onlineOrderHandler, serviceConfigHandler, serviceSettingsHandler, docSequenceHandler, notificationsHandler, queueHandler, billSplitHandler, resourceHandler, commissionRuleHandler, packageHandler, clientHandler, channelHandler, printHandler, printJobsHandler, printAgentAPIHandler, payrollHandler, staffAdminHandler, repairHandler, cfg.HTTP.AllowedOrigins, redisClient, cfg.Treasury.InternalServiceKey, screensaverMediaHandler, mediaStore.MediaHandler(), recipeCOGSBackfillHandler, catalogCostBackfillHandler, maintenanceWindowHandler,
		tenantexport.Handler(sqlDB, tenantexport.Options{Service: "pos", InternalKey: cfg.Treasury.InternalServiceKey}),
		loyaltyMergeHandler,
		handlers.NewTokenOwner(terminalJWTSecret, validator, log).UserID,
		handlers.NewApprovalRequestHandler(log, entClient, approvalSvc, terminalJWTSecret).RegisterRoutes,
		handlers.NewTenantSettingsHandler(log, entClient, auditSvc).RegisterRoutes,
		handlers.NewCashControlHandler(log, cashControlClient).RegisterRoutes,
		handlers.NewOffSystemSheetHandler(log, entClient, orderHandler, mediaStore, auditSvc, rbacSvc, paymentSvc.PublishSaleFinalized).RegisterRoutes,
		recapHandler.RegisterRoutes)

	httpServer := &http.Server{
		Addr:              fmt.Sprintf("%s:%d", cfg.HTTP.Host, cfg.HTTP.Port),
		Handler:           chiRouter,
		ReadTimeout:       cfg.HTTP.ReadTimeout,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      cfg.HTTP.WriteTimeout,
		IdleTimeout:       cfg.HTTP.IdleTimeout,
	}

	return &App{
		cfg:                            cfg,
		log:                            log,
		httpServer:                     httpServer,
		db:                             dbPool,
		entClient:                      entClient,
		cache:                          redisClient,
		events:                         natsConn,
		outboxPublisher:                outboxPub,
		webhookWorker:                  webhookWorker,
		shiftAutoEndWorker:             shiftAutoEndWorker,
		returnsSvc:                     returnsSvc,
		saleFinalizedReconciler:        saleFinalizedReconciler,
		treasuryIntentReconciler:       treasuryIntentReconciler,
		staffPurchaseRetry:             staffPurchaseRetry,
		folioIntentRetry:               paymentSvc,
		kdsHub:                         kdsHub,
		printHub:                       printHub,
		notifHub:                       notifHub,
		layawayReminderScheduler:       layawayReminder,
		arDriftAuditScheduler:          arDriftAudit,
		creditSettlementSyncReconciler: creditSettlementSyncReconciler,
		roomNightlyBillingScheduler:    roomNightlyBilling,
		damageReportReminderScheduler:  damageReportReminder,
		customerReconciler:             customerReconciler,
		roleSync:                       roleSync,
	}, nil
}

func (a *App) Run(ctx context.Context) error {
	// Push the pos role catalogue to auth-api in the background (bounded retries, never blocks).
	a.roleSync.Start(ctx)

	// Start outbox background publisher for POS events
	if a.outboxPublisher != nil {
		go func() {
			if err := a.outboxPublisher.Start(ctx); err != nil {
				a.log.Error("outbox publisher stopped", zap.Error(err))
			}
		}()
		a.log.Info("outbox background publisher started")
	}

	// Start webhook delivery worker — polls pending deliveries every 10s
	if a.webhookWorker != nil {
		go a.webhookWorker.Start(ctx)
		a.log.Info("webhook delivery worker started")
	}

	// Start shift auto-end worker — closes overdue shift sessions every 15 min
	// Raise return credit notes that failed to reach treasury when the return was completed.
	if a.returnsSvc != nil {
		go a.returnsSvc.StartCreditNoteRetry(ctx)
	}

	if a.shiftAutoEndWorker != nil {
		go a.shiftAutoEndWorker.Start(ctx)
	}

	// Start sale.finalized reconciler — republishes completed orders left without a live
	// outbox row (crash-window gap or an exhausted-retry FAILED row) every 5 min
	if a.saleFinalizedReconciler != nil {
		go a.saleFinalizedReconciler.Start(ctx)
	}

	// Start treasury-intent reconciler — retries the deferred cash/manual payment-intent create
	// (see pos-sale-close-async-fanout.md follow-up) for any payment left without one every 2 min
	if a.treasuryIntentReconciler != nil {
		go a.treasuryIntentReconciler.Start(ctx)
	}
	// Staff purchase links that failed to reach erp payroll: retried with backoff every 10 min.
	if a.staffPurchaseRetry != nil {
		go a.staffPurchaseRetry.Start(ctx)
	}
	// Hotel folio payments taken at the desk whose treasury intent failed (S2-20 M-10), every 5 min.
	if a.folioIntentRetry != nil {
		go a.folioIntentRetry.StartFolioIntentRetry(ctx)
	}

	// Start credit-settlement sync reconciler — retries a failed treasury AR receipt for a
	// collected credit-settlement payment every 2 min (see payments/credit_settlement_reconciler.go)
	if a.creditSettlementSyncReconciler != nil {
		go a.creditSettlementSyncReconciler.Start(ctx)
	}

	// KDS/print/notification hubs relay through the shared Broadcaster wired in New (no
	// background loop to start).

	// Start layaway payment-due reminder scheduler — fires once at startup then every 24h
	if a.layawayReminderScheduler != nil {
		go a.layawayReminderScheduler.Start(ctx)
	}

	// Start fleet-wide POS-vs-treasury AR drift audit — see payments/ar_drift_audit.go
	if a.arDriftAuditScheduler != nil {
		go a.arDriftAuditScheduler.Start(ctx)
	}

	// Start incremental per-night room billing (per_day_split booking policy)
	if a.roomNightlyBillingScheduler != nil {
		go a.roomNightlyBillingScheduler.Start(ctx)
	}

	// Start damage-report review SLA reminders
	if a.damageReportReminderScheduler != nil {
		go a.damageReportReminderScheduler.Start(ctx)
	}

	// Link loyalty accounts and client records left unlinked by a CRM outage, every 10 min
	// under a Postgres advisory lock so one replica runs it.
	if a.customerReconciler != nil {
		go a.customerReconciler.Run(ctx)
	}

	a.log.Info("pos service starting", zap.String("addr", a.httpServer.Addr))

	errCh := make(chan error, 1)
	go func() {
		errCh <- a.httpServer.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		if err := a.httpServer.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("http shutdown: %w", err)
		}

		return nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("http server error: %w", err)
	}
}

func (a *App) Close() {
	if a.events != nil {
		if err := a.events.Drain(); err != nil {
			a.log.Warn("nats drain failed", zap.Error(err))
		}
		a.events.Close()
	}

	if a.cache != nil {
		if err := a.cache.Close(); err != nil {
			a.log.Warn("redis close failed", zap.Error(err))
		}
	}

	if a.entClient != nil {
		if err := a.entClient.Close(); err != nil {
			a.log.Warn("ent close failed", zap.Error(err))
		}
	}

	if a.db != nil {
		a.db.Close()
	}

	_ = a.log.Sync()
}
