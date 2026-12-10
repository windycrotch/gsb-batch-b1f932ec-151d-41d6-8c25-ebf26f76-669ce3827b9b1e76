package config

import (
	"fmt"

	"github.com/go-playground/validator/v10"
)

var validate = validator.New()

func (c *Config) Validate() error {
	err := validate.Struct(c)
	if err == nil {
		return nil
	}

	validationErrors, ok := err.(validator.ValidationErrors)
	if !ok {
		return fmt.Errorf("Validate configuration: %w", err)
	}

	for _, fieldErr := range validationErrors {
		return fmt.Errorf(
			"Invalid configuration field %s: failed rule %s",
			fieldErr.Namespace(),
			fieldErr.Tag(),
		)
	}

	return nil
}
