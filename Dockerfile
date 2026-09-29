# The React bundle is embedded into the Go binary, so it must be built first and
# copied to internal/web/dist — the path go:embed reads. Without this stage the
# image ships the placeholder and the site serves the API with no UI.
FROM node:22-alpine AS ui

WORKDIR /ui
COPY web/package.json web/package-lock.json* ./
RUN npm ci || npm install
COPY web/ ./
RUN npm run build

FROM golang:1.25-alpine AS builder

WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=ui /ui/dist ./internal/web/dist
RUN CGO_ENABLED=0 go build -o /summarizator ./cmd/summarizator

FROM alpine:3.20

# ffmpeg encodes the podcast (loudnorm + libmp3lame; Alpine 3.20 ships
# ffmpeg 6.1 with both).
RUN apk add --no-cache ca-certificates tzdata ffmpeg
COPY --from=builder /summarizator /usr/local/bin/summarizator

EXPOSE 8080
ENTRYPOINT ["summarizator"]
