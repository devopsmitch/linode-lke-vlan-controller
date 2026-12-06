APP_NAME := linode-lke-vlan-controller

.PHONY: build test clean

build:
	CGO_ENABLED=0 go build -ldflags="-s -w" -o $(APP_NAME) .

test:
	go test -race ./...

clean:
	rm -f $(APP_NAME)
