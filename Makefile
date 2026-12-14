include .env
export $(shell sed 's/=.*//' .env)
DB_CONNECTION = postgres://${DATABASE_USERNAME}:${DATABASE_PASSWORD}@${DATABASE_URL}
COMMAND ?= new # new:front_views
FILE ?= entity.json

testme:
	env

postgresup:
	docker compose -f docker/postgresql.yml up

postgresdown:
	docker compose -f docker/postgresql.yml down

sqlc:
	cd pkg/db; echo "I'm in backend outbox"; \
	sqlc generate


BASE_API_BE_DIR := api/openapi
# The frontend client is generated into the copy you can TEST — hub's
# submodule — not the sibling clone no consumer builds. Overridable for a
# checkout somewhere else. Only lib/ is wiped; everything beside it is
# hand-authored.
FE_LIB_NAME := outbox-fe-lib
BASE_FE_DIR ?= ../hub/frontend/$(FE_LIB_NAME)
BASE_API_FE_DIR := $(BASE_FE_DIR)/lib

# Define the pattern to search for and replace
SEARCH_STRING_1 := from \'./core
REPLACE_STRING_1 := from \'core-fe-lib/openapi/core/core

SEARCH_STRING_2 := from \'../core
REPLACE_STRING_2 := from \'core-fe-lib/openapi/core/core

BASE_OPENAPI_DIR := pkg/api/openapi

build:
	go build ./...

test:
	go test -v -race ./...

# DB-backed *_Integration tests, on a throwaway Postgres container started by
# the tests themselves (testcontainers), never a developer database.
test-it:
	go test -race -count=1 -tags testutils -run Integration ./...

openapi: check-fe-checkout
	@echo "Generating OpenAPI code"
	@rm -rf $(BASE_API_FE_DIR)
	openapi --input $(BASE_OPENAPI_DIR)/outbox-api.yaml --output $(BASE_API_FE_DIR) --client axios
	@rm -rf $(BASE_API_FE_DIR)/core
	@find $(BASE_API_FE_DIR) -name "*.ts" -type f -exec sed -i '' "s|$(SEARCH_STRING_1)|$(REPLACE_STRING_1)|g" {} +
	@find $(BASE_API_FE_DIR) -name "*.ts" -type f -exec sed -i '' "s|$(SEARCH_STRING_2)|$(REPLACE_STRING_2)|g" {} +
	@echo "Replacement complete."
	
	oapi-codegen -config $(BASE_OPENAPI_DIR)/_oapi-schema-config.yaml $(BASE_OPENAPI_DIR)/outbox-schema.yaml > api/openapi/outbox-schema.go
	oapi-codegen -config $(BASE_OPENAPI_DIR)/_oapi-service-config.yaml $(BASE_OPENAPI_DIR)/outbox-api.yaml > api/openapi/outbox-service.go

update-core-backend:
	@if [ -z "$(VERSION)" ]; then \
		echo "Error: VERSION parameter is required. Use 'vx.x.x' format."; \
		exit 1; \
	fi
	go get -u github.com/cto-up/core-lib@$(VERSION)


release:
	@echo "Creating release"
	@if [ -z "$(VERSION)" ]; then \
		echo "Error: VERSION parameter is required. Use 'vx.x.x' format."; \
		exit 1; \
	fi; \
	gh release create $(VERSION) --title "$(VERSION)" --notes "$(NOTES)"

include .env
export $(shell sed 's/=.*//' .env)
DB_CONNECTION = postgres://${DATABASE_USERNAME}:${DATABASE_PASSWORD}@${DATABASE_URL}


.PHONY: check-fe-checkout postgresup postgresdown sqlc test test-it openapi build update-core-backend test

# Library migrations are 16 digits: YYYYMMDDHHMMSS + source id 03. Consumers
# flatten every library's migrations and their own modules into ONE goose
# namespace, so a bare timestamp can collide with an app migration — which is
# exactly how core-lib v0.2.29 collided with skeells on 20260810120000. The
# 2-digit suffix makes a cross-repo collision arithmetically impossible.
new-migration: ## Create a goose migration (NAME=<snake_case>)
	@if [ -z "$(NAME)" ]; then \
		echo "Error: NAME is required. Example: make new-migration NAME=add_user_index"; \
		exit 1; \
	fi
	@VERSION="$$(date -u +%Y%m%d%H%M%S)03"; \
	FILE="pkg/db/migration/$${VERSION}_$(NAME).sql"; \
	if [ -e "$$FILE" ]; then echo "Error: $$FILE already exists."; exit 1; fi; \
	printf -- '-- +goose Up\n\n\n-- +goose Down\n\n' > "$$FILE"; \
	echo "Created $$FILE"
	@./scripts/check-migration-versions.sh

# The generator writes into a git checkout that must be able to PUSH what it
# produces. A submodule is detached by default, and a client generated onto a
# detached HEAD is a client nobody else can ever receive.
check-fe-checkout:
	@test -e $(BASE_FE_DIR)/.git || { \
		echo "ERROR: $(BASE_FE_DIR) is not a checkout."; \
		echo "       Run: git -C ../hub submodule update --init frontend/$(FE_LIB_NAME)"; \
		exit 1; }
	@cd $(BASE_FE_DIR) && git fetch -q origin 2>/dev/null || true
	@cd $(BASE_FE_DIR) && \
		branch=$$(git symbolic-ref --quiet --short HEAD || echo DETACHED); \
		if [ "$$branch" = "DETACHED" ]; then \
			echo "ERROR: $(BASE_FE_DIR) is on a detached HEAD, so what you generate cannot be pushed."; \
			echo "       Run: make -C ../hub libs-attach"; \
			exit 1; \
		fi; \
		behind=$$(git rev-list --count HEAD..origin/main 2>/dev/null || echo 0); \
		if [ "$$behind" != "0" ]; then \
			echo "ERROR: $(BASE_FE_DIR) is $$behind commit(s) behind origin/main."; \
			echo "       Generating here would build a client against stale source."; \
			echo "       Run: cd $(BASE_FE_DIR) && git pull --ff-only"; \
			exit 1; \
		fi
