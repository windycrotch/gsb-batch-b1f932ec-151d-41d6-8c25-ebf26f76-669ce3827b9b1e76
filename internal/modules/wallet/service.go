package wallet

import (
	"context"
	"strings"

	walletdto "twitter_clone/internal/modules/wallet/dto"
	"twitter_clone/internal/pkg/apperror"
)

// Service interface برای هندلر
type Service interface {
	GetBalance(userID int64) (int64, *apperror.AppError)
	GetLedger(userID int64, limit, offset int) ([]walletdto.LedgerModel, *apperror.AppError)
	Reward(userID int64, amount int64, currencyCode string) *apperror.AppError
	Transfer(fromUserID, toUserID int64, amount int64, currencyCode string) *apperror.AppError
	TopUp(userID int64, amount int64, currencyCode string) *apperror.AppError
}

type WalletService struct {
	repo Repository
}

func NewWalletService(repo Repository) *WalletService {
	return &WalletService{repo}
}

// GetBalance → مستقیم از repo
func (s *WalletService) GetBalance(userID int64) (int64, *apperror.AppError) {
	return s.repo.GetBalance(userID)
}

// GetLedger → تاریخچه تراکنش‌ها (صفحه‌بندی offset سازگار با نسخه قبلی)
func (s *WalletService) GetLedger(userID int64, limit, offset int) ([]walletdto.LedgerModel, *apperror.AppError) {
	return s.repo.GetLedgerEntries(userID, limit, offset)
}

// GetLedgerPage → صفحه‌بندی کلید-محور (cursor) که در حین افزودن تراکنش
// جدید هیچ رکوردی را تکرار یا از قلم نمی‌اندازد.
func (s *WalletService) GetLedgerPage(ctx context.Context, userID int64, limit int, cursor string) (*LedgerPage, *apperror.AppError) {
	pager, ok := s.repo.(LedgerPageRepository)
	if !ok {
		// Fallback for repository implementations that only implement the
		// legacy interface: serve an offset page wrapped in a LedgerPage.
		entries, appErr := s.repo.GetLedgerEntries(userID, limit, 0)
		if appErr != nil {
			return nil, appErr
		}
		return &LedgerPage{Entries: entries}, nil
	}
	return pager.GetLedgerPage(ctx, userID, limit, cursor)
}

// Reward → افزودن ارز برای کاربر (مثلاً انجام challenge یا دریافت gift)
func (s *WalletService) Reward(userID int64, amount int64, currencyCode string) *apperror.AppError {

	// TODO فرد خودش نمیتونه که درخواست بده و موجودیش اضافه بشه باید شرط داشته باشه

	if amount <= 0 {
		return apperror.Validation("reward amount must be positive", nil, nil)
	}
	return s.repo.CreateEntry(userID, nil, amount, "reward", currencyCode)
}

// Transfer — انتقال وجه بین کاربران.
//
// The whole operation (currency check, idempotency claim, locked balance
// check, debit, credit and the two paired ledger rows) runs inside ONE database
// transaction. It is all-or-nothing: any failure rolls back every trace of
// the transfer. Duplicate submissions of the same natural tuple inside the
// dedup window (or the same explicit idempotency key) return the original
// transfer result without writing a second pair of entries.
func (s *WalletService) Transfer(fromUserID, toUserID int64, amount int64, currencyCode string) *apperror.AppError {
	_, appErr := s.TransferWithResult(context.Background(), TransferCommand{
		FromUserID:   fromUserID,
		ToUserID:     toUserID,
		Amount:       amount,
		CurrencyCode: currencyCode,
	})
	return appErr
}

// TransferWithResult runs the validated transfer and returns the logical
// transfer id plus whether the request was an idempotent replay.
func (s *WalletService) TransferWithResult(ctx context.Context, cmd TransferCommand) (*TransferResult, *apperror.AppError) {
	// ---- Input boundaries (also enforced at the HTTP binding layer) ----
	if cmd.FromUserID == cmd.ToUserID {
		return nil, apperror.Validation("cannot transfer to yourself", nil, nil)
	}
	if cmd.Amount <= 0 {
		return nil, apperror.Validation("amount must be a positive integer", nil, nil)
	}
	cmd.CurrencyCode = strings.TrimSpace(cmd.CurrencyCode)
	if cmd.CurrencyCode == "" {
		return nil, apperror.Validation("currency_code is required", nil, nil)
	}

	executor, ok := s.repo.(TransferTxRepository)
	if !ok {
		// A repository without the transactional transfer capability cannot
		// provide the atomicity guarantee; fail loudly instead of silently
		// performing the old non-atomic two-write flow.
		return nil, apperror.Server("wallet repository does not support atomic transfers", nil)
	}
	return executor.TransferTx(ctx, cmd)
}

// TopUp → شارژ حساب (مثلاً خرید سکه یا واریز از TON/USDT)
func (s *WalletService) TopUp(userID int64, amount int64, currencyCode string) *apperror.AppError {
	if amount <= 0 {
		return apperror.Validation("topup amount must be positive", nil, nil)
	}
	return s.repo.CreateEntry(userID, nil, amount, "TOPUP", currencyCode)
}
