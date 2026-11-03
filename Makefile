SHELL := /usr/bin/env bash

.PHONY: build test generate up run stop status demo down

build:
	go build ./...

test:
	go test ./...

# Regenerates deepcopy, CRDs and the typed client from api/.
generate:
	hack/update-codegen.sh

# Creates the kind cluster and installs the CRDs.
up:
	hack/up.sh

# Builds and starts kwok, the provider and the scheduler as local processes.
run:
	hack/run-local.sh start

stop:
	hack/run-local.sh stop

status:
	hack/run-local.sh status

# Runs the demo scenarios with checks.
demo:
	hack/demo.sh

down:
	hack/down.sh
