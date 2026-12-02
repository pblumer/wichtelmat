FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/wichtelmat ./cmd/wichtelmat \
 && mkdir /out/data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/wichtelmat /wichtelmat
# Das Datenverzeichnis gehört dem unprivilegierten Benutzer, damit auch ein
# neu angelegtes Volume beschreibbar ist.
COPY --from=build --chown=65532:65532 /out/data /data
ENV DB_PATH=/data/wichtelmat.db
VOLUME /data
EXPOSE 8080
USER 65532:65532
ENTRYPOINT ["/wichtelmat"]
