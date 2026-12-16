{{/* Match the DNS convention used by the WebSocket reverse proxy. */}}
{{- define "bkci.agentGateway.service" -}}
{{- if .Values.multiCluster.enabled -}}
agent-gateway-{{ .Chart.Name }}-agent-gateway
{{- else -}}
{{ include "bkci.names.fullname" . }}-agent-gateway
{{- end -}}
{{- end -}}

{{/* The gateway uses the same Redis and RabbitMQ settings as the Java services. */}}
{{- define "bkci.agentGateway.connections" -}}
{{- $address := first (splitList "," (include "bkci.rabbitmqAddr" .)) | trim -}}
{{- $user := include "bkci.rabbitmqUser" . | urlquery | replace "+" "%20" -}}
{{- $password := required "Set a shared RabbitMQ password for Agent V2" (include "bkci.rabbitmqPassword" .) | urlquery | replace "+" "%20" -}}
{{- $vhost := include "bkci.rabbitmqVhost" . | urlquery | replace "+" "%20" -}}
AGW_REDIS_ADDR: {{ printf "%s:%s" (include "bkci.redisHost" .) (include "bkci.redisPort" .) | b64enc | quote }}
AGW_REDIS_DB: {{ .Values.config.bkCiRedisDb | toString | b64enc | quote }}
AGW_REDIS_PASSWORD: {{ required "Set a shared Redis password for Agent V2" (include "bkci.redisPassword" .) | b64enc | quote }}
AGW_AMQP_URL: {{ printf "amqp://%s:%s@%s/%s" $user $password $address $vhost | b64enc | quote }}
{{- end -}}
