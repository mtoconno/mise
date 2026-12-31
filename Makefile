.PHONY: run sim build windows test retrain docker docker-up docker-down backup

BIN := bin/mise

# Run locally, reading your Combustion devices over Bluetooth.
run:
	go run ./cmd/mise serve

# Run locally with simulated devices (60x speed; a 12 h cook takes 12 min).
sim:
	MISE_SOURCE=sim go run ./cmd/mise serve

build:
	go build -o $(BIN) ./cmd/mise

# The download for Windows users: one file, which they double-click.
windows:
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o bin/mise.exe ./cmd/mise

test:
	go vet ./...
	go test ./...

# Relearn the model from your cook history (mise also does this on its own
# when a cook is finished or deleted). Restart a running dashboard after.
retrain:
	go run ./cmd/mise retrain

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
