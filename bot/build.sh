#!/bin/sh
# Builds the bot as one static program: build.sh FILE, inside the golang image of docker/DOCKERFILE.
# go-fitz ships MuPDF as a static library, so nothing has to be installed.
set -e
CGO_ENABLED=1 GOOS=linux go build -tags netgo,osusergo \
    -ldflags '-s -w -linkmode external -extldflags "-static"' -o "$1" ./cmd/svc
