.PHONY: run sim build test docker docker-up docker-down backup

BIN := bin/mise

# Run locally, reading your Combustion devices over Bluetooth.
run:
	go run ./cmd/mise serve

# Run locally with simulated devices (60x speed; a 12 h cook takes 12 min).
sim:
	MISE_SOURCE=sim go run ./cmd/mise serve

build:
	go build -o $(BIN) ./cmd/mise

test:
	go vet ./...
	go test ./...

docker:
	docker build -t mise:latest .

docker-up:
	mkdir -p data
	docker compose up -d --build

docker-down:
	docker compose down

# Consistent copy of the database, safe while the app is running.
backup:
	mkdir -p backups
	sqlite3 data/mise.db ".backup backups/mise-$$(date +%Y%m%d-%H%M%S).db"
