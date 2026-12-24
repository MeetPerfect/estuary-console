FROM golang:1.27-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /estuary-console ./cmd/server

FROM gcr.io/distroless/static-debian12
COPY --from=build /estuary-console /estuary-console
ENV ADDR=:8080 DB_PATH=/data/estuary.db
VOLUME ["/data"]
EXPOSE 8080
ENTRYPOINT ["/estuary-console"]
