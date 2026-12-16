{{- define "yce.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "yce.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else if contains (include "yce.name" .) .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name (include "yce.name" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "yce.server.fullname" -}}
{{- printf "%s-server" (include "yce.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "yce.server.configName" -}}
{{- printf "%s-config" (include "yce.server.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "yce.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
app.kubernetes.io/part-of: yce
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{- define "yce.server.selectorLabels" -}}
app.kubernetes.io/name: yce-server
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "yce.metrics.selectorLabels" -}}
app.kubernetes.io/name: yce-victoriametrics
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "yce.metrics.fullname" -}}
{{- printf "%s-victoriametrics" (include "yce.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- /*
Whether this release runs the metrics storage itself: whenever metrics are on
and no external endpoint is named. Naming one turns the bundled storage off.
*/ -}}
{{- define "yce.metrics.bundled" -}}
{{- if and .Values.server.metrics.enabled (empty .Values.server.metrics.storageWriteURL) -}}
true
{{- end -}}
{{- end -}}

{{- define "yce.metrics.tlsSecret" -}}
{{- required "metrics.tls.existingSecret is required while the Chart deploys VictoriaMetrics; it must contain tls.crt and tls.key for the Service DNS name" .Values.metrics.tls.existingSecret -}}
{{- end -}}

{{- define "yce.metrics.serviceHost" -}}
{{- printf "%s.%s.svc.%s" (include "yce.metrics.fullname" .) .Release.Namespace (trimSuffix "." (default "cluster.local" .Values.clusterDomain)) -}}
{{- end -}}

{{- define "yce.metrics.writeURL" -}}
{{- if .Values.server.metrics.storageWriteURL -}}
{{- .Values.server.metrics.storageWriteURL -}}
{{- else -}}
{{- printf "https://%s:8428/api/v1/write" (include "yce.metrics.serviceHost" .) -}}
{{- end -}}
{{- end -}}

{{- define "yce.metrics.queryURL" -}}
{{- if .Values.server.metrics.storageQueryURL -}}
{{- .Values.server.metrics.storageQueryURL -}}
{{- else -}}
{{- printf "https://%s:8428/prometheus" (include "yce.metrics.serviceHost" .) -}}
{{- end -}}
{{- end -}}

{{- define "yce.server.imageTag" -}}
{{- default .Chart.AppVersion .Values.server.image.tag -}}
{{- end -}}

{{- /*
Validated dynamic model egress configuration. Missing keys from an older
release upgraded with --reuse-values default to disabled, preserving the
original default-deny and static-CIDR behavior. The helper is called by every
template that depends on these values so invalid configuration fails rendering
even if a particular resource is otherwise omitted.
*/ -}}
{{- define "yce.modelEgressConfig" -}}
{{- $np := dict -}}
{{- if hasKey .Values "networkPolicy" -}}
  {{- if not (kindIs "map" .Values.networkPolicy) -}}
    {{- fail "networkPolicy must be a map" -}}
  {{- end -}}
  {{- $np = .Values.networkPolicy -}}
{{- end -}}
{{- $raw := dict -}}
{{- if hasKey $np "modelEgress" -}}
  {{- if not (kindIs "map" $np.modelEgress) -}}
    {{- fail "networkPolicy.modelEgress must be a map" -}}
  {{- end -}}
  {{- $raw = $np.modelEgress -}}
{{- end -}}
{{- $npEnabled := true -}}
{{- if hasKey $np "enabled" -}}
  {{- if ne (kindOf $np.enabled) "bool" -}}
    {{- fail "networkPolicy.enabled must be a boolean" -}}
  {{- end -}}
  {{- $npEnabled = $np.enabled -}}
{{- end -}}
{{- $enabled := false -}}
{{- if hasKey $raw "enabled" -}}
  {{- if ne (kindOf $raw.enabled) "bool" -}}
    {{- fail "networkPolicy.modelEgress.enabled must be a boolean" -}}
  {{- end -}}
  {{- $enabled = $raw.enabled -}}
{{- end -}}
{{- if and $enabled (not $npEnabled) -}}
  {{- fail "networkPolicy.modelEgress.enabled requires networkPolicy.enabled=true because the synchronizer updates the Helm-created dedicated NetworkPolicy" -}}
{{- end -}}
{{- if $enabled -}}
  {{- $replicas := 1 -}}
  {{- if and (hasKey .Values "server") (kindIs "map" .Values.server) (hasKey .Values.server "replicaCount") -}}
    {{- $replicasText := printf "%v" .Values.server.replicaCount -}}
    {{- if not (regexMatch "^[0-9]+$" $replicasText) -}}
      {{- fail "server.replicaCount must be an integer when networkPolicy.modelEgress.enabled is true" -}}
    {{- end -}}
    {{- $replicas = atoi $replicasText -}}
  {{- end -}}
  {{- if ne $replicas 1 -}}
    {{- fail "networkPolicy.modelEgress.enabled requires server.replicaCount=1: multiple Server replicas would contend over the same shared target file and dedicated NetworkPolicy" -}}
  {{- end -}}
{{- end -}}
{{- if $enabled -}}
  {{- if hasKey .Values.server "modelProxyURL" -}}
    {{- if and (kindIs "string" .Values.server.modelProxyURL) .Values.server.modelProxyURL -}}
      {{- fail "networkPolicy.modelEgress.enabled is mutually exclusive with server.modelProxyURL; use dynamic direct egress or an explicit stable HTTPS CONNECT proxy, not both" -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
{{- $hosts := list -}}
{{- if hasKey $raw "allowedHosts" -}}
  {{- if not (kindIs "slice" $raw.allowedHosts) -}}
    {{- fail "networkPolicy.modelEgress.allowedHosts must be a list of exact FQDNs" -}}
  {{- end -}}
  {{- range $raw.allowedHosts -}}
    {{- if not (kindIs "string" .) -}}
      {{- fail "networkPolicy.modelEgress.allowedHosts must contain only strings" -}}
    {{- end -}}
    {{- $host := lower . -}}
    {{- if not (regexMatch "^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$" $host) -}}
      {{- fail "networkPolicy.modelEgress.allowedHosts must contain exact FQDNs without wildcard, scheme, port, path or IP address" -}}
    {{- end -}}
    {{- if regexMatch "^[0-9.]+$" $host -}}
      {{- fail "networkPolicy.modelEgress.allowedHosts must contain exact FQDNs without wildcard, scheme, port, path or IP address" -}}
    {{- end -}}
    {{- if not (has $host $hosts) -}}
      {{- $hosts = append $hosts $host -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
{{- if and $enabled (eq (len $hosts) 0) -}}
  {{- fail "networkPolicy.modelEgress.allowedHosts is required when networkPolicy.modelEgress.enabled is true" -}}
{{- end -}}
{{- $ports := list -}}
{{- if hasKey $raw "allowedPorts" -}}
  {{- if not (kindIs "slice" $raw.allowedPorts) -}}
    {{- fail "networkPolicy.modelEgress.allowedPorts must be a list of TCP ports" -}}
  {{- end -}}
  {{- range $raw.allowedPorts -}}
    {{- $portText := printf "%v" . -}}
    {{- if not (regexMatch "^[0-9]+$" $portText) -}}
      {{- fail "networkPolicy.modelEgress.allowedPorts must contain only integers between 1 and 65535" -}}
    {{- end -}}
    {{- $port := atoi $portText -}}
    {{- if or (lt $port 1) (gt $port 65535) -}}
      {{- fail "networkPolicy.modelEgress.allowedPorts must contain only integers between 1 and 65535" -}}
    {{- end -}}
    {{- if not (has $port $ports) -}}
      {{- $ports = append $ports $port -}}
    {{- end -}}
  {{- end -}}
{{- else -}}
  {{- $ports = list 443 -}}
{{- end -}}
{{- if and $enabled (eq (len $ports) 0) -}}
  {{- fail "networkPolicy.modelEgress.allowedPorts must not be empty when networkPolicy.modelEgress.enabled is true; omit it to keep the default port 443" -}}
{{- end -}}
{{- $portStrings := list -}}
{{- range $ports -}}
  {{- $portStrings = append $portStrings (printf "%v" .) -}}
{{- end -}}
{{- $privateCIDRs := list -}}
{{- if hasKey $raw "allowedPrivateCIDRs" -}}
  {{- if not (kindIs "slice" $raw.allowedPrivateCIDRs) -}}
    {{- fail "networkPolicy.modelEgress.allowedPrivateCIDRs must be a list of CIDRs" -}}
  {{- end -}}
  {{- range $raw.allowedPrivateCIDRs -}}
    {{- if not (kindIs "string" .) -}}
      {{- fail "networkPolicy.modelEgress.allowedPrivateCIDRs must contain only strings" -}}
    {{- end -}}
    {{- $cidr := . -}}
    {{- if ne $cidr (trim $cidr) -}}
      {{- fail "networkPolicy.modelEgress.allowedPrivateCIDRs entries must not contain surrounding whitespace" -}}
    {{- end -}}
    {{- $parts := splitList "/" $cidr -}}
    {{- if ne (len $parts) 2 -}}
      {{- fail "networkPolicy.modelEgress.allowedPrivateCIDRs must contain canonical CIDRs" -}}
    {{- end -}}
    {{- $addr := index $parts 0 -}}
    {{- $bitsText := index $parts 1 -}}
    {{- if not (regexMatch "^[0-9]+$" $bitsText) -}}
      {{- fail "networkPolicy.modelEgress.allowedPrivateCIDRs must contain canonical CIDRs" -}}
    {{- end -}}
    {{- $bits := atoi $bitsText -}}
    {{- if contains ":" $cidr -}}
      {{- if or (not (regexMatch "^[0-9A-Fa-f:]+$" $addr)) (lt $bits 1) (gt $bits 128) -}}
        {{- fail "networkPolicy.modelEgress.allowedPrivateCIDRs must contain canonical IPv4 or IPv6 CIDRs with a non-zero prefix" -}}
      {{- end -}}
      {{- $lowerAddr := lower $addr -}}
      {{- if or (eq $lowerAddr "::") (hasPrefix "fe80:" $lowerAddr) (hasPrefix "ff" $lowerAddr) (eq $cidr "fd00:ec2::254/128") -}}
        {{- fail "networkPolicy.modelEgress.allowedPrivateCIDRs must not cover loopback, link-local, metadata, multicast or unspecified space" -}}
      {{- end -}}
    {{- else -}}
      {{- if or (not (regexMatch "^((25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])\\.){3}(25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])$" $addr)) (lt $bits 1) (gt $bits 32) -}}
        {{- fail "networkPolicy.modelEgress.allowedPrivateCIDRs must contain canonical IPv4 or IPv6 CIDRs with a non-zero prefix" -}}
      {{- end -}}
      {{- if or (eq $addr "0.0.0.0") (hasPrefix "127." $addr) (hasPrefix "169.254." $addr) (regexMatch "^(22[4-9]|23[0-9]|24[0-9]|25[0-5])\\." $addr) (eq $cidr "100.100.100.200/32") -}}
        {{- fail "networkPolicy.modelEgress.allowedPrivateCIDRs must not cover loopback, link-local, metadata, multicast or unspecified space" -}}
      {{- end -}}
    {{- end -}}
    {{- if not (has $cidr $privateCIDRs) -}}
      {{- $privateCIDRs = append $privateCIDRs $cidr -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
{{- $apiCIDRs := list -}}
{{- if hasKey $raw "apiServerEgressCIDRs" -}}
  {{- if not (kindIs "slice" $raw.apiServerEgressCIDRs) -}}
    {{- fail "networkPolicy.modelEgress.apiServerEgressCIDRs must be a list of exact /32 or /128 addresses" -}}
  {{- end -}}
  {{- range $raw.apiServerEgressCIDRs -}}
    {{- if not (kindIs "string" .) -}}
      {{- fail "networkPolicy.modelEgress.apiServerEgressCIDRs must contain only strings" -}}
    {{- end -}}
    {{- $cidr := . -}}
    {{- if ne $cidr (trim $cidr) -}}
      {{- fail "networkPolicy.modelEgress.apiServerEgressCIDRs entries must not contain surrounding whitespace" -}}
    {{- end -}}
    {{- $parts := splitList "/" $cidr -}}
    {{- if ne (len $parts) 2 -}}
      {{- fail "networkPolicy.modelEgress.apiServerEgressCIDRs must contain exact /32 or /128 addresses, not broad subnets" -}}
    {{- end -}}
    {{- $addr := index $parts 0 -}}
    {{- if contains ":" $cidr -}}
      {{- if or (ne (index $parts 1) "128") (not (regexMatch "^[0-9A-Fa-f:]+$" $addr)) (eq (lower $addr) "::") -}}
        {{- fail "networkPolicy.modelEgress.apiServerEgressCIDRs must contain exact /32 or /128 addresses, not broad subnets" -}}
      {{- end -}}
    {{- else -}}
      {{- if or (ne (index $parts 1) "32") (not (regexMatch "^((25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])\\.){3}(25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])$" $addr)) (eq $addr "0.0.0.0") -}}
        {{- fail "networkPolicy.modelEgress.apiServerEgressCIDRs must contain exact /32 or /128 addresses, not broad subnets" -}}
      {{- end -}}
    {{- end -}}
    {{- if not (has $cidr $apiCIDRs) -}}
      {{- $apiCIDRs = append $apiCIDRs $cidr -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
{{- $apiPort := 443 -}}
{{- if hasKey $raw "apiServerEgressPort" -}}
  {{- $apiPortText := printf "%v" $raw.apiServerEgressPort -}}
  {{- if not (regexMatch "^[0-9]+$" $apiPortText) -}}
    {{- fail "networkPolicy.modelEgress.apiServerEgressPort must be an integer between 1 and 65535" -}}
  {{- end -}}
  {{- $apiPort = atoi $apiPortText -}}
  {{- if or (lt $apiPort 1) (gt $apiPort 65535) -}}
    {{- fail "networkPolicy.modelEgress.apiServerEgressPort must be an integer between 1 and 65535" -}}
  {{- end -}}
{{- end -}}
{{- $apiRules := list -}}
{{- if hasKey $raw "apiServerEgressRules" -}}
  {{- if not (kindIs "slice" $raw.apiServerEgressRules) -}}
    {{- fail "networkPolicy.modelEgress.apiServerEgressRules must be a list of {cidr, port} pairs" -}}
  {{- end -}}
  {{- range $entry := $raw.apiServerEgressRules -}}
    {{- if not (kindIs "map" $entry) -}}
      {{- fail "networkPolicy.modelEgress.apiServerEgressRules must be a list of {cidr, port} pairs" -}}
    {{- end -}}
    {{- if or (ne (len $entry) 2) (not (hasKey $entry "cidr")) (not (hasKey $entry "port")) -}}
      {{- fail "networkPolicy.modelEgress.apiServerEgressRules entries must contain exactly cidr and port" -}}
    {{- end -}}
    {{- if not (kindIs "string" $entry.cidr) -}}
      {{- fail "networkPolicy.modelEgress.apiServerEgressRules cidr must be a string" -}}
    {{- end -}}
    {{- $cidr := $entry.cidr -}}
    {{- if ne $cidr (trim $cidr) -}}
      {{- fail "networkPolicy.modelEgress.apiServerEgressRules entries must not contain surrounding whitespace" -}}
    {{- end -}}
    {{- $parts := splitList "/" $cidr -}}
    {{- if ne (len $parts) 2 -}}
      {{- fail "networkPolicy.modelEgress.apiServerEgressRules must contain exact /32 or /128 addresses, not broad subnets" -}}
    {{- end -}}
    {{- $addr := index $parts 0 -}}
    {{- if contains ":" $cidr -}}
      {{- if or (ne (index $parts 1) "128") (not (regexMatch "^[0-9A-Fa-f:]+$" $addr)) (eq (lower $addr) "::") -}}
        {{- fail "networkPolicy.modelEgress.apiServerEgressRules must contain exact /32 or /128 addresses, not broad subnets" -}}
      {{- end -}}
    {{- else -}}
      {{- if or (ne (index $parts 1) "32") (not (regexMatch "^((25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])\\.){3}(25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])$" $addr)) (eq $addr "0.0.0.0") -}}
        {{- fail "networkPolicy.modelEgress.apiServerEgressRules must contain exact /32 or /128 addresses, not broad subnets" -}}
      {{- end -}}
    {{- end -}}
    {{- $portText := printf "%v" $entry.port -}}
    {{- if not (regexMatch "^[0-9]+$" $portText) -}}
      {{- fail "networkPolicy.modelEgress.apiServerEgressRules port must be an integer between 1 and 65535" -}}
    {{- end -}}
    {{- $port := atoi $portText -}}
    {{- if or (lt $port 1) (gt $port 65535) -}}
      {{- fail "networkPolicy.modelEgress.apiServerEgressRules port must be an integer between 1 and 65535" -}}
    {{- end -}}
    {{- $key := printf "%s|%d" $cidr $port -}}
    {{- $seen := false -}}
    {{- range $existing := $apiRules -}}
      {{- if eq (printf "%s|%d" $existing.cidr $existing.port) $key -}}
        {{- $seen = true -}}
      {{- end -}}
    {{- end -}}
    {{- if not $seen -}}
      {{- $apiRules = append $apiRules (dict "cidr" $cidr "port" $port) -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
{{- if and (gt (len $apiCIDRs) 0) (gt (len $apiRules) 0) -}}
  {{- fail "networkPolicy.modelEgress.apiServerEgressRules cannot be combined with apiServerEgressCIDRs; use one form" -}}
{{- end -}}
{{- if gt (len $apiRules) 0 -}}
  {{- if and (hasKey $raw "apiServerEgressPort") (ne (int $apiPort) 443) -}}
    {{- fail "networkPolicy.modelEgress.apiServerEgressRules cannot be combined with a non-default apiServerEgressPort; put each port in the pair" -}}
  {{- end -}}
{{- else -}}
  {{- range $cidr := $apiCIDRs -}}
    {{- $apiRules = append $apiRules (dict "cidr" $cidr "port" (int $apiPort)) -}}
  {{- end -}}
{{- end -}}
{{- if and $enabled (eq (len $apiRules) 0) -}}
  {{- fail "networkPolicy.modelEgress.apiServerEgressCIDRs is required (or set apiServerEgressRules with exact cidr/port pairs) when model egress is enabled: name the exact Kubernetes API /32 or /128 address(es) reachable by this Pod" -}}
{{- end -}}
{{- $durationPattern := "^[1-9][0-9]*(ms|s|m|h)$" -}}
{{- $resolveInterval := "60s" -}}
{{- if hasKey $raw "resolveInterval" -}}
  {{- if not (kindIs "string" $raw.resolveInterval) -}}
    {{- fail "networkPolicy.modelEgress.resolveInterval must be a duration string such as 60s" -}}
  {{- end -}}
  {{- if not (regexMatch $durationPattern $raw.resolveInterval) -}}
    {{- fail "networkPolicy.modelEgress.resolveInterval must be a positive duration string such as 60s" -}}
  {{- end -}}
  {{- $resolveInterval = $raw.resolveInterval -}}
{{- end -}}
{{- $resolveTimeout := "5s" -}}
{{- if hasKey $raw "resolveTimeout" -}}
  {{- if not (kindIs "string" $raw.resolveTimeout) -}}
    {{- fail "networkPolicy.modelEgress.resolveTimeout must be a duration string such as 5s" -}}
  {{- end -}}
  {{- if not (regexMatch $durationPattern $raw.resolveTimeout) -}}
    {{- fail "networkPolicy.modelEgress.resolveTimeout must be a positive duration string such as 5s" -}}
  {{- end -}}
  {{- $resolveTimeout = $raw.resolveTimeout -}}
{{- end -}}
{{- $maxStale := "5m" -}}
{{- if hasKey $raw "maxStale" -}}
  {{- if not (kindIs "string" $raw.maxStale) -}}
    {{- fail "networkPolicy.modelEgress.maxStale must be a duration string such as 5m" -}}
  {{- end -}}
  {{- if not (regexMatch $durationPattern $raw.maxStale) -}}
    {{- fail "networkPolicy.modelEgress.maxStale must be a positive duration string such as 5m" -}}
  {{- end -}}
  {{- $maxStale = $raw.maxStale -}}
{{- end -}}
{{- $syncWaitTimeout := "15s" -}}
{{- if hasKey $raw "syncWaitTimeout" -}}
  {{- if not (kindIs "string" $raw.syncWaitTimeout) -}}
    {{- fail "networkPolicy.modelEgress.syncWaitTimeout must be a duration string such as 15s" -}}
  {{- end -}}
  {{- if not (regexMatch $durationPattern $raw.syncWaitTimeout) -}}
    {{- fail "networkPolicy.modelEgress.syncWaitTimeout must be a positive duration string such as 15s" -}}
  {{- end -}}
  {{- $syncWaitTimeout = $raw.syncWaitTimeout -}}
{{- end -}}
{{- $maxAddresses := 32 -}}
{{- if hasKey $raw "maxAddresses" -}}
  {{- $maxAddressesText := printf "%v" $raw.maxAddresses -}}
  {{- if not (regexMatch "^[0-9]+$" $maxAddressesText) -}}
    {{- fail "networkPolicy.modelEgress.maxAddresses must be an integer between 1 and 256" -}}
  {{- end -}}
  {{- $maxAddresses = atoi $maxAddressesText -}}
  {{- if or (lt $maxAddresses 1) (gt $maxAddresses 256) -}}
    {{- fail "networkPolicy.modelEgress.maxAddresses must be an integer between 1 and 256" -}}
  {{- end -}}
{{- end -}}
{{- $config := dict
  "enabled" $enabled
  "allowedHosts" $hosts
  "allowedHostsCSV" (join "," $hosts)
  "allowedPorts" $ports
  "allowedPortsCSV" (join "," $portStrings)
  "allowedPrivateCIDRs" $privateCIDRs
  "allowedPrivateCIDRsCSV" (join "," $privateCIDRs)
  "apiServerEgressCIDRs" $apiCIDRs
  "apiServerEgressPort" $apiPort
  "apiServerEgressRules" $apiRules
  "resolveInterval" $resolveInterval
  "resolveTimeout" $resolveTimeout
  "maxStale" $maxStale
  "maxAddresses" $maxAddresses
  "syncWaitTimeout" $syncWaitTimeout
-}}
{{- $config | toJson -}}
{{- end -}}

{{- define "yce.modelEgress.policyName" -}}
{{- printf "%s-model-egress" (include "yce.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "yce.modelEgress.serviceAccountName" -}}
{{- printf "%s-model-egress-sync" (include "yce.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "yce.modelEgress.targetFile" -}}
/var/run/yce/model-egress/target.json
{{- end -}}
