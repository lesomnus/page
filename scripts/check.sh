#!/bin/sh
set -eu

cd "$(dirname "$0")/.."

go tool pd doctor .
go tool pd gen --check --ts .
go build ./...
go test -race ./...
npm run build --prefix ts
