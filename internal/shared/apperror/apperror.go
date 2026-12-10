package apperror

/* Stable codes the client can rely on */
const (
	CodeNotFound   = "NOT_FOUND"
	CodeConflict   = "CONFLICT"
	CodeBadRequest = "BAD_REQUEST"

	CodeCapacityExceeded = "CAPACITY_EXCEEDED"
	CodeWaitTimeout      = "WAIT_TIMEOUT"

	CodeRenewalNotAllowed  = "RENEWAL_NOT_ALLOWED"
	CodePermitNotActive    = "PERMIT_NOT_ACTIVE"
	CodePermitExpired      = "PERMIT_EXPIRED"
	CodeMaxLifetimeReached = "MAX_LIFETIME_REACHED"
)

// AppError is an error that knows how it should be shown to the client.
//
// Status, Code and Message are safe to send to the client.
// Err is the real cause and is only for logs.
type AppError struct {
	Status        int
	Code          string
	Message       string
	IsOperational bool
	Err           error
}

func (e *AppError) Error() string {
	if e.Err != nil {
		return e.Message + ": " + e.Err.Error()
	}

	return e.Message
}

/* Unwrap lets errors.Is / errors.As reach the real cause */
func (e *AppError) Unwrap() error {
	return e.Err
}

func New(status int, code, message string, err error, is_operational bool) *AppError {
	return &AppError{
		Status:        status,
		Code:          code,
		Message:       message,
		IsOperational: is_operational,
		Err:           err,
	}
}
