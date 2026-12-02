FROM debian:bookworm-slim@sha256:734a72b3d6142a71993b4bc580ca01d8ca687f77a2c422d96a961d3376b179bc
COPY agents-server /usr/local/bin/agents-server
COPY web /srv/web
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates \
    && rm -rf /var/lib/apt/lists/* \
    && install -d -o 65532 -g 65532 /var/lib/agents-anywhere/files
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/agents-server"]
