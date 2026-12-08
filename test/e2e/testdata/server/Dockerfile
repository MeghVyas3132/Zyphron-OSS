# The self-deploy end-to-end test's server image: deploy/server/Dockerfile's
# final stage, with the binary built on the host (CI builds
# deploy/server/Dockerfile itself in its own job).
FROM gcr.io/distroless/static-debian12
COPY zyphron /zyphron
EXPOSE 7800
ENTRYPOINT ["/zyphron", "server"]
