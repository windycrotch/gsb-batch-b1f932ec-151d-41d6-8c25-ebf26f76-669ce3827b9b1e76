PROD

# HTTP framework

go get github.com/gin-gonic/gin

# ORM and PostgreSQL driver

go get gorm.io/gorm
go get gorm.io/driver/postgres

# Environment configuration

go get github.com/joho/godotenv

# Validation

go get github.com/go-playground/validator/v10

# Swagger integration

go get github.com/swaggo/gin-swagger
go get github.com/swaggo/files

# PostgreSQL driver error inspection

go get github.com/jackc/pgx/v5

DEV

# Swagger generator

go install github.com/swaggo/swag/cmd/swag@latest

# Migration CLI

go install -tags 'postgres' github.com/golang-migrate/migrate/v4/cmd/migrate@latest

# Hot reload

go install github.com/air-verse/air@latest

# Race condition check in docker

docker run --rm -v "${PWD}:/app" -v gomod:/go/pkg/mod -w /app golang:1.27 go test ./internal/modules/permits/ -race -v -count=1 -run test_name

# Swagger

go install github.com/swaggo/swag/cmd/swag@latest

go get github.com/swaggo/gin-swagger
go get github.com/swaggo/files

swag init -g cmd/api/main.go // Handlers in the main
swag init -g cmd/api/main.go --parseInternal // Handlers inside package

go install github.com/pressly/goose/v3/cmd/goose@latest
# Build the URL from .env so it always matches the database container's user and password
set -a; source .env; set +a
export DATABASE_URL="postgres://$DB_USER:$DB_PASSWORD@$DB_HOST:$DB_PORT/$DB_NAME?sslmode=$DB_SSLMODE"
goose -dir migrations postgres "$DATABASE_URL" status or up or down

# Seed data (run after migrations; seeds are not tracked as schema versions)

goose -dir seeds -no-versioning postgres "$DATABASE_URL" up
