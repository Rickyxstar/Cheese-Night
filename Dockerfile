FROM --platform=$BUILDPLATFORM golang:1.27.5 AS build
WORKDIR /src
COPY . .
ARG TARGETOS TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/cheese-night . \
    && mkdir /out/data

# Nothing but the app: no shell, no package manager, no root.
FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /out/cheese-night /cheese-night
COPY --from=build --chown=65532:65532 --chmod=700 /out/data /data
USER 65532:65532
ENV DATA_DIR=/data
EXPOSE 8080
ENTRYPOINT ["/cheese-night"]
