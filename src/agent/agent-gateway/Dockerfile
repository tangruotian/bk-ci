FROM scratch
COPY ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY agent-gateway /agent-gateway
USER 65532:65532
ENTRYPOINT ["/agent-gateway"]
