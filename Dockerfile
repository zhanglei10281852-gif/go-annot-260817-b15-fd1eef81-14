# syntax=docker/dockerfile:1.7

# ---- build stage ----
FROM golang:1.26-bookworm AS builder
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
ARG TARGETOS=linux
ARG TARGETARCH=amd64
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /out/evbattery ./cmd/server

# ---- runtime stage: only the executable ----
FROM scratch
COPY --from=builder /out/evbattery /evbattery
EXPOSE 57548
USER 65532:65532
ENTRYPOINT ["/evbattery"]
