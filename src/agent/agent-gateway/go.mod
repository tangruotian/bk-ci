module github.com/TencentBlueKing/bk-ci/agentgateway

go 1.23.7

replace github.com/TencentBlueKing/bk-ci/agentprotocol => ../protocol

require (
	github.com/TencentBlueKing/bk-ci/agentprotocol v0.0.0-00010101000000-000000000000
	github.com/golang-jwt/jwt/v5 v5.4.0
	github.com/google/uuid v1.6.0
	github.com/gorilla/websocket v1.5.0
	github.com/rabbitmq/amqp091-go v1.10.0
	github.com/redis/go-redis/v9 v9.7.0
	golang.org/x/sync v0.10.0
	golang.org/x/time v0.8.0
	google.golang.org/protobuf v1.36.5
)

require (
	github.com/cespare/xxhash/v2 v2.2.0 // indirect
	github.com/dgryski/go-rendezvous v0.0.0-20200823014737-9f7001d12a5f // indirect
)
