# Static Go binary on distroless: no shell, no package manager, runs as non-root.
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /relay .

FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build /relay /relay
USER nonroot:nonroot
EXPOSE 2525
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s CMD ["/relay", "-healthcheck"]
ENTRYPOINT ["/relay"]
