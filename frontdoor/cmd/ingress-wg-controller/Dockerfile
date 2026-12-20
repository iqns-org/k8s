# Build context must be the module root (frontdoor/).
#   docker build -f cmd/ingress-wg-controller/Dockerfile -t ingress-wg-controller:dev .
FROM golang:1.23-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG CGO_ENABLED=0
RUN go build -trimpath -ldflags="-s -w" -o /app ./cmd/ingress-wg-controller

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /app /app
USER nonroot:nonroot
ENTRYPOINT ["/app"]
