FROM golang:1.22 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /trading-service .

FROM gcr.io/distroless/static
COPY --from=build /trading-service /trading-service
EXPOSE 8080
ENTRYPOINT ["/trading-service"]
