# Build on the target architecture. Select runtime for Docker or export the final stage.
FROM golang:1.25-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY internal/ internal/
COPY web/ web/
RUN CGO_ENABLED=1 go build -mod=readonly -trimpath -o /out/tanktactics .

FROM debian:bookworm-slim AS runtime
COPY --from=build /out/tanktactics /usr/local/bin/tanktactics
USER 10001:10001
ENTRYPOINT ["/usr/local/bin/tanktactics", "-listen", "0.0.0.0:8080", "-data", "/data", "-secure-cookies"]

FROM scratch
COPY --from=build /out/tanktactics /tanktactics