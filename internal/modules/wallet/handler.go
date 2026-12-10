package wallet

import (
	"context"
	"net/http"
	"strconv"

	walletdto "twitter_clone/internal/modules/wallet/dto"
	"twitter_clone/internal/pkg/apperror"

	"github.com/labstack/echo/v4"
)

type Handler struct {
	service Service
}

func NewWalletHandler(service Service) *Handler {
	return &Handler{service: service}
}

//
// GetBalance
//

// GetBalance godoc
// @Summary      Get wallet balance
// @Description  Returns the current wallet balance of the authenticated user
// @Tags         Wallet
// @Produce      json
// @Success      200 {object} walletdto.BalanceRes "Wallet balance in smallest unit"
// @Failure      401 {object} apperror.AppError "Unauthorized, missing or invalid token"
// @Failure      500 {object} apperror.AppError "Internal server error"
// @Router       /wallet/balance [get]
func (h *Handler) GetBalance(c echo.Context) error {
	userID := c.Get("userID").(int64)

	balance, err := h.service.GetBalance(userID)
	if err != nil {
		return c.JSON(err.StatusCode, err)
	}

	res := walletdto.BalanceRes{Balance: balance}
	return c.JSON(http.StatusOK, res)
}

//
// GetLedger
//

func mapLedgerModelsToDTO(models []walletdto.LedgerModel) []walletdto.LedgerEntry {
	dtos := make([]walletdto.LedgerEntry, len(models))
	for i, m := range models {
		dtos[i] = walletdto.LedgerEntry{
			ID:        m.ID,
			Amount:    m.Amount,
			EntryType: m.EntryType,
			RefUserID: m.RefUserID,
			CreatedAt: m.CreatedAt,
		}
	}
	return dtos
}

// GetLedger godoc
// @Summary      Get wallet transaction history
// @Description  Returns paginated transaction history (ledger entries) of the authenticated user, newest first. Use cursor/next_cursor for stable keyset pagination: passing the previous response's next_cursor never repeats or skips entries when new transfers arrive while paging. limit/offset remain supported for simple offset paging.
// @Tags         Wallet
// @Produce      json
// @Param        limit   query int false "Number of records to return (default 20, max 100)"
// @Param        offset  query int false "Offset for legacy offset pagination (default 0)"
// @Param        cursor  query string false "Opaque cursor from the previous page's next_cursor (stable pagination)"
// @Success      200 {object} walletdto.LedgerRes "List of ledger entries"
// @Failure      401 {object} apperror.AppError "Unauthorized, missing or invalid token"
// @Failure      400 {object} apperror.AppError "Invalid cursor"
// @Failure      500 {object} apperror.AppError "Internal server error"
// @Router       /wallet/ledger [get]
func (h *Handler) GetLedger(c echo.Context) error {
	userID := c.Get("userID").(int64)

	limit, _ := strconv.Atoi(c.QueryParam("limit"))
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	offset, _ := strconv.Atoi(c.QueryParam("offset"))
	if offset < 0 {
		offset = 0
	}
	cursor := c.QueryParam("cursor")

	// Stable keyset path: used when a cursor is supplied OR for the first page
	// (offset == 0). An empty cursor means "newest page"; the response carries
	// next_cursor so clients can walk history without repeats/misses even when
	// new transfers arrive mid-paging. The legacy LIMIT/OFFSET path is retained
	// only for callers that explicitly page with offset > 0.
	if cursor != "" || offset == 0 {
		pager, ok := h.service.(ledgerPageService)
		if !ok {
			return c.JSON(http.StatusInternalServerError, apperror.Server("ledger cursor pagination is not supported", nil))
		}
		page, err := pager.GetLedgerPage(c.Request().Context(), userID, limit, cursor)
		if err != nil {
			return c.JSON(err.StatusCode, err)
		}
		return c.JSON(http.StatusOK, walletdto.LedgerRes{
			Total:      page.Total,
			Entries:    mapLedgerModelsToDTO(page.Entries),
			NextCursor: page.NextCursor,
		})
	}

	// Legacy offset path. Ordering is (created_at DESC, id DESC) so ties are
	// deterministic; for live data, prefer cursor pagination for the
	// no-duplicate/no-miss guarantee across concurrent inserts.
	entries, err := h.service.GetLedger(userID, limit, offset)
	if err != nil {
		return c.JSON(err.StatusCode, err)
	}

	entriesDTO := mapLedgerModelsToDTO(entries)
	res := walletdto.LedgerRes{
		Total:   int64(len(entriesDTO)),
		Entries: entriesDTO,
	}

	return c.JSON(http.StatusOK, res)
}

// ledgerPageService is the optional stable-pagination capability implemented
// by *WalletService.
type ledgerPageService interface {
	GetLedgerPage(ctx context.Context, userID int64, limit int, cursor string) (*LedgerPage, *apperror.AppError)
}

// transferResultService is the optional idempotency-aware transfer capability
// implemented by *WalletService.
type transferResultService interface {
	TransferWithResult(ctx context.Context, cmd TransferCommand) (*TransferResult, *apperror.AppError)
}

//
// Reward
//

// Reward godoc
// @Summary      Reward user with coins
// @Description  Adds coins to the authenticated user's wallet (e.g. challenge reward)
// @Tags         Wallet
// @Accept       json
// @Produce      json
// @Param        data body walletdto.RewardReq true "Reward payload"
// @Success      200 {object} walletdto.RewardRes "Reward added successfully"
// @Failure      400 {object} apperror.AppError "Validation failed (e.g. negative amount)"
// @Failure      401 {object} apperror.AppError "Unauthorized, missing or invalid token"
// @Failure      500 {object} apperror.AppError "Internal server error"
// @Router       /wallet/reward [post]
func (h *Handler) Reward(c echo.Context) error {
	userID := c.Get("userID").(int64)

	var req walletdto.RewardReq
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, apperror.Validation("invalid payload", nil, err))
	}

	appErr := h.service.Reward(userID, req.Amount, req.CurrencyCode)
	if appErr != nil {
		return c.JSON(appErr.StatusCode, appErr)
	}

	res := walletdto.RewardRes{Message: "Reward added successfully"}
	return c.JSON(http.StatusOK, res)
}

//
// Transfer
//

// Transfer godoc
// @Summary      Transfer coins to another user
// @Description  Atomically transfers coins from the authenticated user to the target user. The debit and credit plus both ledger entries commit in one transaction (all-or-nothing). Identical (from,to,amount,currency) requests repeated within the dedup window, or retries carrying the same Idempotency-Key/idempotency_key, apply exactly once and return duplicated=true.
// @Tags         Wallet
// @Accept       json
// @Produce      json
// @Param        Idempotency-Key header string false "Optional client idempotency key for safe retries"
// @Param        data body walletdto.TransferReq true "Transfer payload"
// @Success      200 {object} walletdto.TransferRes "Transfer successful (or idempotent replay)"
// @Failure      400 {object} apperror.AppError "Validation failed (bad amount, self-transfer, missing/invalid currency, insufficient balance)"
// @Failure      401 {object} apperror.AppError "Unauthorized"
// @Failure      500 {object} apperror.AppError "Internal server error or transaction failure (no half transfer is persisted)"
// @Router       /wallet/transfer [post]
func (h *Handler) Transfer(c echo.Context) error {
	fromUserID := c.Get("userID").(int64)

	var req walletdto.TransferReq
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, apperror.Validation("invalid payload: amount must be a positive integer", nil, err))
	}

	// Header key takes precedence over the body field.
	idempotencyKey := req.IdempotencyKey
	if headerKey := c.Request().Header.Get("Idempotency-Key"); headerKey != "" {
		idempotencyKey = headerKey
	}

	cmd := TransferCommand{
		FromUserID:     fromUserID,
		ToUserID:       req.ToUserID,
		Amount:         req.Amount,
		CurrencyCode:   req.CurrencyCode,
		IdempotencyKey: idempotencyKey,
	}

	// Prefer the idempotency-aware service path (production wiring always
	// provides it); fall back to the legacy interface for custom mocks.
	if ts, ok := h.service.(transferResultService); ok {
		result, appErr := ts.TransferWithResult(c.Request().Context(), cmd)
		if appErr != nil {
			return c.JSON(appErr.StatusCode, appErr)
		}
		message := "Transfer successful"
		if result.Duplicated {
			message = "Transfer already processed; idempotent replay returned the original result"
		}
		return c.JSON(http.StatusOK, walletdto.TransferRes{
			Message:    message,
			TransferID: result.TransferID,
			Duplicated: result.Duplicated,
		})
	}

	if appErr := h.service.Transfer(fromUserID, req.ToUserID, req.Amount, req.CurrencyCode); appErr != nil {
		return c.JSON(appErr.StatusCode, appErr)
	}
	return c.JSON(http.StatusOK, walletdto.TransferRes{
		Message: "Transfer successful",
	})
}
