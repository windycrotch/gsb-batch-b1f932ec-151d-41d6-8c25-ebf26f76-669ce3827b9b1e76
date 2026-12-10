package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	channelconfig "gorixpay/internal/channel/config"
	channelrouter "gorixpay/internal/channel/router"
	paymentmodel "gorixpay/internal/payment/model"
	pluginpayment "gorixpay/internal/plugin/payment"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	ErrOrderNotFound     = errors.New("payment order not found")
	ErrOrderNotStartable = errors.New("payment order cannot be started")
)

// defaultClaimTTL bounds how long a "creating" attempt may hold an order in
// processing before a later Start treats the claim as abandoned. A process
// that crashes (or is restarted) between claiming the order and recording the
// plugin outcome never writes that outcome, and without a recovery window the
// order would stay in processing forever — payable by nobody. Five minutes is
// far beyond any real channel create call, so a live claim is never recycled
// underneath its owner.
const defaultClaimTTL = 5 * time.Minute

// errRecoveryLost reports that a concurrent starter finished the same stale
// recovery first; the caller reloads the order and continues down the normal
// path with whatever state won.
var errRecoveryLost = errors.New("stale claim recovered by another starter")

type Result struct {
	Order   paymentmodel.Order
	Channel channelrouter.Channel
	Action  pluginpayment.Action
}

type Service struct {
	db        *gorm.DB
	router    *channelrouter.Router
	now       func() time.Time
	configs   *channelconfig.Service
	publicURL string
	claimTTL  time.Duration
}

func New(db *gorm.DB, router *channelrouter.Router, now func() time.Time) *Service {
	return NewConfigured(db, router, now, nil, "")
}

func NewConfigured(db *gorm.DB, router *channelrouter.Router, now func() time.Time, configs *channelconfig.Service, publicURL string) *Service {
	if now == nil {
		now = time.Now
	}
	return &Service{db: db, router: router, now: now, configs: configs, publicURL: strings.TrimRight(publicURL, "/"), claimTTL: defaultClaimTTL}
}

// WithClaimTTL returns a copy of the service with a different stale-claim
// window. Tests use it to avoid waiting out the five-minute default.
func (service *Service) WithClaimTTL(ttl time.Duration) *Service {
	copied := *service
	copied.claimTTL = ttl
	return &copied
}

func (service *Service) Start(ctx context.Context, tradeNo string) (Result, error) {
	return service.StartWithOptions(ctx, tradeNo, StartOptions{})
}

// StartOptions carries the per-request payment hints the V1/V2 entrypoints accept
// and upstream keeps in the request scope while it starts the channel
// (Epay/includes/lib/api/Pay.php:296-310): the payment method
// (web/jump/jsapi/scan), the device class, and the jsapi/scan parameters.
type StartOptions struct {
	Method    string
	Device    string
	SubOpenID string
	SubAppID  string
	AuthCode  string
	IsApplet  bool
}

// StartWithOptions starts (or resumes) a payment with request hints. Start keeps
// the old signature so every existing caller behaves the same.
func (service *Service) StartWithOptions(ctx context.Context, tradeNo string, options StartOptions) (Result, error) {
	var order paymentmodel.Order
	if err := service.db.WithContext(ctx).Where("trade_no = ?", tradeNo).First(&order).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return Result{}, ErrOrderNotFound
		}
		return Result{}, err
	}
	if order.Status == paymentmodel.StatusProcessing {
		// A previous starter already claimed this order. Reuse the payment
		// action it produced instead of entering the channel twice; if its
		// claim died mid-flight (restart, crash), recover the order to
		// pending so this call can claim it again below.
		reused, recovered, err := service.reuseOrRecover(ctx, order)
		if err != nil {
			return Result{}, err
		}
		if reused != nil {
			return *reused, nil
		}
		order = recovered
	}
	if order.Status != paymentmodel.StatusPending {
		return Result{}, ErrOrderNotStartable
	}
	channel, plugin, err := service.router.Select(ctx, order.PaymentType)
	if err != nil {
		return Result{}, err
	}
	configuration := make(map[string]string)
	if service.configs != nil {
		decoded, err := service.configs.Decrypt(channel.ID, channel.ConfigEncrypted)
		if err != nil {
			return Result{}, err
		}
		// api_url/pid/key stay available for epay-style plugins; Extra carries the
		// plugin-specific settings and overrides a same-named legacy key.
		configuration = decoded.Values()
	}
	attempt, err := service.claim(ctx, order.ID, channel.ID)
	if err != nil {
		return Result{}, err
	}
	notifyURL := order.NotifyURL
	if service.publicURL != "" {
		notifyURL = service.publicURL + "/api/v1/payment/callback/" + channel.PluginCode + "/" + channel.ID
	}
	action, pluginErr := plugin.CreatePayment(ctx, pluginpayment.CreateRequest{
		TradeNo:       order.TradeNo,
		Amount:        order.Amount,
		Currency:      order.Currency,
		Description:   order.Name,
		PaymentType:   order.PaymentType,
		NotifyURL:     notifyURL,
		ReturnURL:     stringValue(order.ReturnURL),
		ClientIP:      stringValue(order.ClientIP),
		Method:        strings.ToLower(strings.TrimSpace(options.Method)),
		Configuration: configuration,
		Extra:         requestExtra(service.publicURL, order, options),
	})
	if pluginErr == nil {
		pluginErr = action.Validate()
	}
	if pluginErr != nil {
		message := pluginErr.Error()
		now := service.now().UTC()
		updateErr := service.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := tx.Model(&paymentmodel.Attempt{}).
				Where("id = ? AND status = ?", attempt.ID, paymentmodel.AttemptCreating).
				Updates(map[string]any{"status": paymentmodel.AttemptFailed, "error_message": message, "updated_at": now}).Error; err != nil {
				return err
			}
			return tx.Model(&paymentmodel.Order{}).
				Where("id = ? AND status = ?", order.ID, paymentmodel.StatusProcessing).
				Updates(map[string]any{"status": paymentmodel.StatusPending, "updated_at": now}).Error
		})
		if updateErr != nil {
			return Result{}, updateErr
		}
		return Result{}, pluginErr
	}
	now := service.now().UTC()
	err = service.db.WithContext(ctx).Model(&paymentmodel.Attempt{}).
		Where("id = ? AND status = ?", attempt.ID, paymentmodel.AttemptCreating).
		Updates(map[string]any{
			"status":         paymentmodel.AttemptSucceeded,
			"action_type":    string(action.Type),
			"action_payload": encodeAction(action),
			"updated_at":     now,
		}).Error
	if err != nil {
		return Result{}, err
	}
	order.Status = paymentmodel.StatusProcessing
	order.UpdatedAt = now
	return Result{Order: order, Channel: channel, Action: action}, nil
}

func (service *Service) claim(ctx context.Context, orderID, channelID string) (paymentmodel.Attempt, error) {
	var attempt paymentmodel.Attempt
	err := service.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now := service.now().UTC()
		result := tx.Model(&paymentmodel.Order{}).
			Where("id = ? AND status = ?", orderID, paymentmodel.StatusPending).
			Updates(map[string]any{"status": paymentmodel.StatusProcessing, "updated_at": now})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrOrderNotStartable
		}
		var count int64
		if err := tx.Model(&paymentmodel.Attempt{}).Where("order_id = ?", orderID).Count(&count).Error; err != nil {
			return err
		}
		attempt = paymentmodel.Attempt{
			ID: uuid.NewString(), OrderID: orderID, ChannelID: &channelID, AttemptNo: int(count) + 1,
			Status: paymentmodel.AttemptCreating, CreatedAt: now, UpdatedAt: now,
		}
		return tx.Create(&attempt).Error
	})
	return attempt, err
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// reuseOrRecover decides what a Start on an already processing order means:
//
//   - the latest attempt succeeded: replay its stored action, so a retried or
//     double-clicked start gets the very payment the buyer already has instead
//     of a second channel call;
//   - the latest attempt is still "creating" past the claim TTL: the starter
//     that owned it is gone, so the attempt is failed and the order returns to
//     pending for this call to claim;
//   - anything else (a live claim inside the TTL, or a claim another starter
//     is recovering right now): the order stays untouched and Start answers
//     ErrOrderNotStartable, a retryable refusal.
//
// It returns the replayed result, or the order as it stands after any
// recovery so the caller can continue down the normal path.
func (service *Service) reuseOrRecover(ctx context.Context, order paymentmodel.Order) (*Result, paymentmodel.Order, error) {
	var attempt paymentmodel.Attempt
	err := service.db.WithContext(ctx).
		Where("order_id = ?", order.ID).
		Order("attempt_no DESC").First(&attempt).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// processing without any attempt is only possible when the claim
			// transaction itself was rolled back after the status update was
			// observed; treat it as recoverable immediately.
			return service.recover(ctx, order, nil)
		}
		return nil, order, err
	}
	switch attempt.Status {
	case paymentmodel.AttemptSucceeded:
		if result, ok := service.replayedResult(ctx, order, attempt); ok {
			return result, order, nil
		}
		return nil, order, nil
	case paymentmodel.AttemptCreating:
		ttl := service.claimTTL
		if ttl <= 0 {
			ttl = defaultClaimTTL
		}
		if service.now().UTC().Sub(attempt.UpdatedAt.UTC()) < ttl {
			return nil, order, nil
		}
		return service.recover(ctx, order, &attempt)
	default:
		return nil, order, nil
	}
}

// replayedResult rebuilds the Result a succeeded attempt produced. A missing
// channel row or an undecodable payload answers false, which degrades to the
// retryable ErrOrderNotStartable instead of a half-populated response.
func (service *Service) replayedResult(ctx context.Context, order paymentmodel.Order, attempt paymentmodel.Attempt) (*Result, bool) {
	if strings.TrimSpace(attempt.ActionPayload) == "" {
		return nil, false
	}
	var action pluginpayment.Action
	if err := json.Unmarshal([]byte(attempt.ActionPayload), &action); err != nil {
		return nil, false
	}
	if action.Type == "" {
		action.Type = pluginpayment.ActionType(attempt.ActionType)
	}
	if action.Type == "" {
		return nil, false
	}
	var channel channelrouter.Channel
	if attempt.ChannelID != nil && strings.TrimSpace(*attempt.ChannelID) != "" {
		if err := service.db.WithContext(ctx).Where("id = ?", *attempt.ChannelID).First(&channel).Error; err != nil {
			channel = channelrouter.Channel{ID: *attempt.ChannelID}
		}
	}
	return &Result{Order: order, Channel: channel, Action: action}, true
}

// recover fails the stale "creating" attempt and returns the order to pending,
// atomically, so exactly one concurrent starter wins the recovery. Losing the
// race is not an error: the order is reloaded and handed back in whichever
// state the winner left it.
func (service *Service) recover(ctx context.Context, order paymentmodel.Order, attempt *paymentmodel.Attempt) (*Result, paymentmodel.Order, error) {
	now := service.now().UTC()
	err := service.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if attempt != nil {
			result := tx.Model(&paymentmodel.Attempt{}).
				Where("id = ? AND status = ?", attempt.ID, paymentmodel.AttemptCreating).
				Updates(map[string]any{
					"status":        paymentmodel.AttemptFailed,
					"error_message": "stale claim recovered",
					"updated_at":    now,
				})
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return errRecoveryLost
			}
		}
		result := tx.Model(&paymentmodel.Order{}).
			Where("id = ? AND status = ?", order.ID, paymentmodel.StatusProcessing).
			Updates(map[string]any{"status": paymentmodel.StatusPending, "updated_at": now})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errRecoveryLost
		}
		return nil
	})
	if err != nil && !errors.Is(err, errRecoveryLost) {
		return nil, order, err
	}
	var reloaded paymentmodel.Order
	if lookupErr := service.db.WithContext(ctx).Where("id = ?", order.ID).First(&reloaded).Error; lookupErr != nil {
		return nil, order, lookupErr
	}
	return nil, reloaded, nil
}

// encodeAction serializes the plugin action so the cashier can replay a started
// payment without calling the upstream channel again. A non-serializable action
// degrades to an empty payload instead of failing an otherwise valid payment.
func encodeAction(action pluginpayment.Action) string {
	encoded, err := json.Marshal(action)
	if err != nil {
		return ""
	}
	return string(encoded)
}

// requestExtra merges the request hints into the plugin Extra map. Empty values
// stay out so a plugin can tell "not supplied" from "supplied empty", and the
// buyer falls back to the persisted order field for cashier-started payments.
func requestExtra(siteURL string, order paymentmodel.Order, options StartOptions) map[string]string {
	extra := map[string]string{"site_url": siteURL}
	set := func(key, value string) {
		if strings.TrimSpace(value) != "" {
			extra[key] = value
		}
	}
	set("device", strings.ToLower(strings.TrimSpace(options.Device)))
	set("method", strings.ToLower(strings.TrimSpace(options.Method)))
	buyer := options.SubOpenID
	if strings.TrimSpace(buyer) == "" {
		buyer = stringValue(order.Buyer)
	}
	set("sub_openid", buyer)
	set("sub_appid", options.SubAppID)
	set("auth_code", options.AuthCode)
	if options.IsApplet {
		extra["is_applet"] = "1"
	}
	return extra
}
