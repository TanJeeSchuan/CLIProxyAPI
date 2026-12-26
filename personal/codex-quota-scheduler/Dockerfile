# Match the proxy's Debian runtime. This builds only the mounted plugin.
FROM docker.io/library/golang:1.26-bookworm@sha256:a446c5af8caa4baa7ca94c57ed5c790ad749df3e5795c2fbf429c54c6488655a AS build
WORKDIR /src
ENV TMPDIR=/.scratch
# JefferyZhang2019/cpa-plugin-codex-quota-scheduler v0.3.2
RUN mkdir "$TMPDIR" && git init -q && \
    git fetch --depth=1 https://github.com/JefferyZhang2019/cpa-plugin-codex-quota-scheduler.git f27aa969ec726a5cc01bdbfcd588cae49306f452 && \
    git checkout -q --detach FETCH_HEAD && go mod download
COPY refresh.patch /refresh.patch
RUN git update-index --refresh && git apply --index --unidiff-zero /refresh.patch && git diff --cached --check && \
    go test -count=1 -timeout=2m ./... && go vet ./...
RUN mkdir /out && cp LICENSE /out/ && \
    version=0.3.2+personal.1 && \
    go build -trimpath -buildvcs=false -buildmode=c-shared -ldflags="-s -w -X main.pluginVersion=$version" \
        -o "/out/codex-quota-scheduler-v$version.so" .

FROM scratch
COPY --from=build /out/LICENSE /out/*.so /
