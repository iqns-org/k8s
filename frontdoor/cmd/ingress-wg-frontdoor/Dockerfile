# Build context must be the module root (frontdoor/).
#   docker build -f cmd/ingress-wg-frontdoor/Dockerfile -t ingress-wg-frontdoor:dev .
FROM golang:1.23-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG CGO_ENABLED=0
RUN go build -trimpath -ldflags="-s -w" -o /app ./cmd/ingress-wg-frontdoor

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /app /app
USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/app"]
