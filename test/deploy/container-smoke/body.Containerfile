FROM docker.io/library/golang:1.25.0-bookworm
WORKDIR /src
COPY . .
RUN go build -p 2 -o /out/neondoll-shellbody ./cmd/neondoll-shellbody

FROM docker.io/library/golang:1.25.0-bookworm
COPY --from=0 /out/neondoll-shellbody /usr/local/bin/neondoll-shellbody
ENTRYPOINT ["neondoll-shellbody"]
