# Built by GoReleaser: the binary is compiled outside and copied in, so the
# image holds nothing but the static binary on a distroless base.
# Pinned by digest; Dependabot bumps the tag and the digest together.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
ARG TARGETPLATFORM
COPY ${TARGETPLATFORM}/tabularium /usr/local/bin/tabularium
WORKDIR /data
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/tabularium"]
CMD ["-config=/etc/tabularium/config.yaml"]
