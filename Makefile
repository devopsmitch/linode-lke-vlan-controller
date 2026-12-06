APP_NAME := linode-lke-vlan-controller

.PHONY: build test run clean

build:
	CGO_ENABLED=0 go build -ldflags="-s -w" -o $(APP_NAME) .

test:
	go test -race ./...

run: build
	set -a; . ./.env; set +a; ./$(APP_NAME)

clean:
	rm -f $(APP_NAME)
