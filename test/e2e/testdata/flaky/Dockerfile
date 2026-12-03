# The binary is built on the host (GOOS=linux) by the test.
FROM scratch
ARG VERSION=dev
ARG FAIL_RATE=0
ENV VERSION=$VERSION FAIL_RATE=$FAIL_RATE
COPY flaky /flaky
EXPOSE 8080
ENTRYPOINT ["/flaky"]
