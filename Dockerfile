FROM golang:1.27-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/awsched ./cmd/awsched
RUN install -d -m 0700 /out/root/data

FROM scratch AS minimal
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build --chown=1000:1000 /out/root/ /
COPY --from=build /out/awsched /usr/local/bin/awsched
ENV DATA_DIR=/data TZ=Asia/Jakarta
VOLUME /data
USER 1000:1000
HEALTHCHECK --interval=30s --timeout=5s --retries=3 CMD ["/usr/local/bin/awsched", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/awsched"]
CMD ["serve"]
