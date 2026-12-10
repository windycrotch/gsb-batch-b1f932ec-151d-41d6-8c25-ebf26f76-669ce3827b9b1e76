package validation

import (
	"errors"

	"github.com/go-playground/validator/v10"
)

func FormatValidationErrors(err error) map[string]string {
	var ve validator.ValidationErrors
	if errors.As(err, &ve) {
		out := make(map[string]string)
		for _, fe := range ve {
			out[fe.Field()] = "Failed validation on rule: " + fe.Tag()
		}
		return out
	}
	return map[string]string{"error": err.Error()}
}
