IMAGE ?= hn-digest
TAG   ?= latest

.PHONY: build test up down logs

build:
	docker build -t $(IMAGE):$(TAG) .

test:
	go test ./...

# docker compose: the service, Postgres and the site on http://localhost:8080.
up:
	docker compose up -d --build

down:
	docker compose down

logs:
	docker compose logs -f summarizator
