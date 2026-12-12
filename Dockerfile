FROM scratch
COPY dist/codex-relay-linux-amd64 /codex-relay
COPY dist/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
USER 1000:1000
EXPOSE 8788
ENTRYPOINT ["/codex-relay"]
CMD ["server", "--listen", ":8788", "--data", "/data/relay.db", "--admin-token-file", "/run/secrets/admin-token"]
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s CMD ["/codex-relay", "health"]
