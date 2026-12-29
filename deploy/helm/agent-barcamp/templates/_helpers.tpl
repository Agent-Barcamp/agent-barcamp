{{- define "agent-barcamp.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "agent-barcamp.selectorLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{/* The connector's pods must not match the server's Service, PDB or Deployment. */}}
{{- define "agent-barcamp.connectorSelectorLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}-connector
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: connector
{{- end -}}

{{- define "agent-barcamp.labels" -}}
{{ include "agent-barcamp.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
{{- end -}}

{{/* Whether the server checks service-account tokens. */}}
{{- define "agent-barcamp.inClusterAgents" -}}
{{- if or .Values.inClusterAgents.enabled .Values.connector.enabled }}true{{ end -}}
{{- end -}}

{{/* Whether the server's ConfigMap has anything to hold. */}}
{{- define "agent-barcamp.serverConfigMap" -}}
{{- if or (eq .Values.access.provider "static") (include "agent-barcamp.inClusterAgents" .) .Values.sessionConfig }}true{{ end -}}
{{- end -}}

{{/*
What a service's repositories, tickets and rooms name, as the rooms of the
services file, which servers before 0.19.0 read too.
*/}}
{{- define "agent-barcamp.serviceRooms" -}}
{{- $repos := .repositories | default list -}}
{{- $tickets := .tickets | default list -}}
{{- $others := list -}}
{{- range .rooms -}}
{{- if and (eq .kind "repo") .key -}}
{{- $repos = append $repos .key -}}
{{- else if and (eq .kind "task") .key -}}
{{- $tickets = append $tickets .key -}}
{{- else -}}
{{- $others = append $others . -}}
{{- end -}}
{{- end -}}
{{- $rooms := list -}}
{{- range uniq $repos }}{{ $rooms = append $rooms (dict "kind" "repo" "key" .) }}{{ end -}}
{{- range uniq $tickets }}{{ $rooms = append $rooms (dict "kind" "task" "key" .) }}{{ end -}}
{{- concat $rooms (uniq $others) | toJson -}}
{{- end -}}

{{/* The services file: the configured services plus the connector's. */}}
{{- define "agent-barcamp.services" -}}
{{- $services := list -}}
{{- range .Values.inClusterAgents.services -}}
{{- $service := omit . "repositories" "tickets" "rooms" -}}
{{- $_ := set $service "rooms" (include "agent-barcamp.serviceRooms" . | fromJsonArray) -}}
{{- $services = append $services $service -}}
{{- end -}}
{{- if .Values.connector.enabled -}}
{{- $named := dict "repositories" (list) "tickets" (list) "rooms" (list) -}}
{{- range .Values.connector.participants -}}
{{- $_ := set $named "repositories" (concat $named.repositories (.repositories | default list)) -}}
{{- $_ := set $named "tickets" (concat $named.tickets (.tickets | default list)) -}}
{{- $_ := set $named "rooms" (concat $named.rooms (.rooms | default list)) -}}
{{- end -}}
{{- $services = append $services (dict
  "namespace" .Release.Namespace
  "serviceAccount" (printf "%s-connector" (include "agent-barcamp.fullname" .))
  "name" .Values.connector.service.name
  "team" (required "connector.service.team is required" .Values.connector.service.team)
  "rooms" (include "agent-barcamp.serviceRooms" $named | fromJsonArray)
  "readTranscripts" .Values.connector.service.readTranscripts) -}}
{{- end -}}
{{- dict "services" $services | toPrettyJson -}}
{{- end -}}

{{- define "agent-barcamp.image" -}}
{{- if .Values.image.digest -}}
{{ .Values.image.repository }}@{{ .Values.image.digest }}
{{- else -}}
{{ .Values.image.repository }}:{{ .Values.image.tag | default .Chart.AppVersion }}
{{- end -}}
{{- end -}}
