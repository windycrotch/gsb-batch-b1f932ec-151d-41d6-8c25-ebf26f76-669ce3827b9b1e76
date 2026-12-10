package internal

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/rasadov/EcommerceAPI/payment/config"
	"github.com/rasadov/EcommerceAPI/payment/dto"
	"github.com/rasadov/EcommerceAPI/payment/models"
)

// ParseWebhook verifies the signature and parses a payment webhook into a
// Transaction WITHOUT writing an HTTP response. The reliable webhook handler
// uses it so it can durably record the callback (inbox + unique transaction +
// order-status outbox) before returning 200; a processing failure yields a
// non-2xx response and the provider retries, while the unique ledger makes
// the retry idempotent.
func (d *dodoClient) ParseWebhook(r *http.Request) (*models.Transaction, error) {
	if r.Method != http.MethodPost {
		return nil, errors.New("method not allowed")
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	defer r.Body.Close()

	signature := r.Header.Get("webhook-signature")
	h := hmac.New(sha256.New, []byte(config.DodoWebhookSecret))
	h.Write(body)
	expectedSignature := hex.EncodeToString(h.Sum(nil))
	if !hmac.Equal([]byte(signature), []byte(expectedSignature)) {
		return nil, errors.New("invalid webhook signature")
	}

	var payload dto.WebhookPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}

	transaction := &models.Transaction{
		OrderId:      payload.Data.Metadata.OrderId,
		UserId:       payload.Data.Metadata.UserId,
		CustomerId:   payload.Data.Customer.CustomerID,
		PaymentId:    payload.Data.PaymentId,
		TotalPrice:   payload.Data.TotalAmount,
		SettledPrice: payload.Data.SettledAmount,
		Currency:     string(payload.Data.Currency),
		Status:       string(payload.Data.Status),
	}
	switch payload.Type {
	case "payment.succeeded":
		transaction.Status = string(models.Success)
	case "payment.failed":
		transaction.Status = string(models.Failed)
	}
	return transaction, nil
}

// webhookParser is implemented by the real Dodo client. The test mock used by
// the legacy unit tests does not need it because those tests exercise the
// legacy Service path directly.
type webhookParser interface {
	ParseWebhook(r *http.Request) (*models.Transaction, error)
}
