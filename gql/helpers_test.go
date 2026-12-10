package gql

import (
	"github.com/dgrijalva/jwt-go"
	"github.com/tengen-io/server/models"
	"github.com/tengen-io/server/repository"
	"time"
)

// testSigningKey matches the key hard-coded in auth_test.go's JWT parse
// callback. The production signing key comes from the environment; tests use
// this fixed value instead.
const testSigningKey = "supersecret"

// makeTestAuth builds an auth value usable by tests without requiring the
// TENGEN_JWT_SECRET_KEY / TENGEN_BCRYPT_COST environment variables.
func makeTestAuth(repo repository.Repository) auth {
	return auth{
		repo:        repo,
		signingKey:  []byte(testSigningKey),
		jwtLifetime: 24 * time.Hour,
		bcryptCost:  4,
	}
}

// signJWT / validateJWT shims preserve the original test call sites, which
// invoke these on the server rather than on its auth collaborator.
func (s *server) signJWT(identity models.Identity) (string, error) {
	return s.auth.signJWT(identity)
}

func (s *server) validateJWT(token string) (*jwt.Token, error) {
	return s.auth.validateJWT(token)
}
