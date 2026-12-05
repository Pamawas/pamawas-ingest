package models

import (
	"encoding/json"
	"sort"
	"strings"
	"time"
)

// CommonEvent represents the normalized event schema.
type CommonEvent struct {
	ID            string    `json:"id"`
	Source        string    `json:"source"`
	SourceEventID string    `json:"source_event_id,omitempty"`
	Fingerprint   string    `json:"fingerprint,omitempty"`
	Type          string    `json:"type"`
	Timestamp     string    `json:"timestamp"` // ISO8601 string
	OccurredAt    time.Time `json:"-"`
	Service       string    `json:"service,omitempty"`
	Environment   string    `json:"environment,omitempty"`
	Severity      string    `json:"severity,omitempty"`
	Title         string    `json:"title,omitempty"`
	Status        string    `json:"status,omitempty"`
	// Summary, Description and AlertValue are the source alert's own
	// annotations: what the rule says is wrong, in the rule author's words.
	// They are separate from Title (the alert name) because Grafana's
	// alertname identifies the condition while its annotations explain it.
	Summary       string              `json:"summary,omitempty"`
	Description   string              `json:"description,omitempty"`
	AlertValue    string              `json:"alert_value,omitempty"`
	SourceURL     string              `json:"source_url,omitempty"`
	SilenceURL    string              `json:"silence_url,omitempty"`
	Labels        map[string]string   `json:"labels,omitempty"`
	RawPayload    interface{}         `json:"raw_payload,omitempty"`
	ConditionRef  *ConditionReference `json:"condition_ref,omitempty"`
	SchemaVersion int                 `json:"schema_version,omitempty"`
}

// WebhookRequest represents the v1 generic webhook request
type WebhookRequest struct {
	SchemaVersion int    `json:"schema_version"`
	SourceEventID string `json:"source_event_id,omitempty"`
	Type          string `json:"type"`
	OccurredAt    string `json:"occurred_at"`
	Service       string `json:"service"`
	// The concrete entity the alert is about (Grafana: the `instance` label,
	// falling back to `job`). This is what tells a human what is down; a
	// Grafana alert's default payload names no service at all.
	Target string `json:"target,omitempty"`
	// The scrape job that produced the alert (Grafana: the `job` label).
	Job string `json:"job,omitempty"`

	Environment string `json:"environment"`
	Severity    string `json:"severity,omitempty"`
	Title       string `json:"title,omitempty"`
	Status      string `json:"status,omitempty"`
	// Summary, Description and AlertValue carry the source alert's
	// annotations. Grafana's alertname is only the rule's identity; the
	// summary and description are what tell a reader what actually happened.
	Summary     string                 `json:"summary,omitempty"`
	Description string                 `json:"description,omitempty"`
	AlertValue  string                 `json:"alert_value,omitempty"`
	SourceURL   string                 `json:"source_url,omitempty"`
	SilenceURL  string                 `json:"silence_url,omitempty"`
	Labels      map[string]string      `json:"labels,omitempty"`
	RawPayload  map[string]interface{} `json:"raw_payload,omitempty"`
	// ConditionRef is populated only by a trusted source normalizer. Generic
	// webhook callers cannot supply it directly.
	ConditionRef *ConditionReference `json:"-"`
}

// ConditionReference identifies one source-owned alert condition instance.
// It contains identity only: no metric expression, threshold, title rule, or
// incident-specific recovery logic can be injected through this contract.
type ConditionReference struct {
	Version      int               `json:"version"`
	Source       string            `json:"source"`
	Evaluator    string            `json:"evaluator"`
	ResourceType string            `json:"resource_type"`
	ResourceID   string            `json:"resource_id"`
	InstanceID   string            `json:"instance_id"`
	TenantID     string            `json:"tenant_id,omitempty"`
	Labels       map[string]string `json:"labels"`
}

// WebhookResponse represents the response to webhook requests
type WebhookResponse struct {
	RequestID string `json:"request_id"`
	Data      struct {
		EventID   string `json:"event_id"`
		Status    string `json:"status"`
		Duplicate bool   `json:"duplicate"`
	} `json:"data"`
	Error *ErrorResponse `json:"error,omitempty"`
}

// ErrorResponse represents the error envelope
type ErrorResponse struct {
	Code    string        `json:"code"`
	Message string        `json:"message"`
	Details []ErrorDetail `json:"details,omitempty"`
}

// ErrorDetail represents a single error detail
type ErrorDetail struct {
	Field  string `json:"field"`
	Reason string `json:"reason"`
}

// ValidationError represents a validation error with details
type ValidationError struct {
	Details []ErrorDetail
}

func (e *ValidationError) Error() string {
	return "webhook request validation failed"
}

// HealthResponse represents the health check response
type HealthResponse struct {
	Status    string `json:"status"`
	Timestamp string `json:"timestamp,omitempty"`
	Error     string `json:"error,omitempty"`
}

// ReadyResponse represents the readiness check response
type ReadyResponse struct {
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// ValidSeverity checks if the severity is valid
func ValidSeverity(s string) bool {
	switch s {
	case "debug", "info", "warning", "high", "critical":
		return true
	default:
		return false
	}
}

// ValidStatus checks if the event status is valid
func ValidStatus(s string) bool {
	switch s {
	case "firing", "resolved", "informational":
		return true
	default:
		return false
	}
}

// ValidEventType checks if the event type is valid
func ValidEventType(s string) bool {
	return s == "alert" || s == "event"
}

func containsControl(value string) bool {
	return strings.IndexFunc(value, func(r rune) bool { return r < 32 || r == 127 }) >= 0
}

// ValidateConditionReference validates the source-owned condition identity.
func ValidateConditionReference(ref *ConditionReference) []ErrorDetail {
	if ref == nil {
		return nil
	}
	var details []ErrorDetail
	if ref.Version != 1 {
		details = append(details, ErrorDetail{Field: "condition_ref.version", Reason: "must equal 1"})
	}
	if strings.TrimSpace(ref.Source) == "" || len(ref.Source) > 128 || containsControl(ref.Source) {
		details = append(details, ErrorDetail{Field: "condition_ref.source", Reason: "required, bounded, and free of control characters"})
	}
	if strings.TrimSpace(ref.Evaluator) == "" || len(ref.Evaluator) > 128 || containsControl(ref.Evaluator) {
		details = append(details, ErrorDetail{Field: "condition_ref.evaluator", Reason: "required, bounded, and free of control characters"})
	}
	if strings.TrimSpace(ref.ResourceType) == "" || len(ref.ResourceType) > 128 || containsControl(ref.ResourceType) {
		details = append(details, ErrorDetail{Field: "condition_ref.resource_type", Reason: "required, bounded, and free of control characters"})
	}
	if strings.TrimSpace(ref.ResourceID) == "" || len(ref.ResourceID) > 256 || containsControl(ref.ResourceID) {
		details = append(details, ErrorDetail{Field: "condition_ref.resource_id", Reason: "required, bounded, and free of control characters"})
	}
	if strings.TrimSpace(ref.InstanceID) == "" || len(ref.InstanceID) > 256 || containsControl(ref.InstanceID) {
		details = append(details, ErrorDetail{Field: "condition_ref.instance_id", Reason: "required, bounded, and free of control characters"})
	}
	if len(ref.TenantID) > 128 || containsControl(ref.TenantID) {
		details = append(details, ErrorDetail{Field: "condition_ref.tenant_id", Reason: "must be bounded and free of control characters"})
	}
	if len(ref.Labels) > 64 {
		details = append(details, ErrorDetail{Field: "condition_ref.labels", Reason: "at most 64 labels"})
	}
	for key, value := range ref.Labels {
		if strings.TrimSpace(key) == "" || len(key) > 128 || containsControl(key) {
			details = append(details, ErrorDetail{Field: "condition_ref.labels", Reason: "label names must be non-empty, bounded, and free of control characters"})
			break
		}
		if len(value) > 512 || containsControl(value) {
			details = append(details, ErrorDetail{Field: "condition_ref.labels." + key, Reason: "value must be bounded and free of control characters"})
		}
	}
	return details
}

// ValidateWebhookRequest validates a webhook request
func ValidateWebhookRequest(req *WebhookRequest) []ErrorDetail {
	var details []ErrorDetail

	if req.SchemaVersion != 1 {
		details = append(details, ErrorDetail{Field: "schema_version", Reason: "must be 1"})
	}

	if req.Type == "" {
		details = append(details, ErrorDetail{Field: "type", Reason: "required"})
	} else if !ValidEventType(req.Type) {
		details = append(details, ErrorDetail{Field: "type", Reason: "must be 'alert' or 'event'"})
	}

	if req.OccurredAt == "" {
		details = append(details, ErrorDetail{Field: "occurred_at", Reason: "required"})
	} else if _, err := time.Parse(time.RFC3339, req.OccurredAt); err != nil {
		details = append(details, ErrorDetail{Field: "occurred_at", Reason: "must be RFC3339"})
	}

	// Service is optional at this layer: Grafana's default payload names no
	// service, only a target and job. The generic webhook enforces it at its
	// own boundary, where the caller controls the payload shape.
	if req.Environment == "" {
		details = append(details, ErrorDetail{Field: "environment", Reason: "required"})
	}

	if req.Severity != "" && !ValidSeverity(req.Severity) {
		details = append(details, ErrorDetail{Field: "severity", Reason: "must be one of: debug, info, warning, high, critical"})
	}

	if req.Title == "" {
		details = append(details, ErrorDetail{Field: "title", Reason: "required"})
	}

	if req.Status != "" && !ValidStatus(req.Status) {
		details = append(details, ErrorDetail{Field: "status", Reason: "must be one of: firing, resolved, informational"})
	}

	// Annotation text is rendered verbatim in notifications and reports, so it
	// is bounded here rather than trusted from the source payload.
	if len(req.Summary) > 1024 {
		details = append(details, ErrorDetail{Field: "summary", Reason: "at most 1024 characters"})
	}
	if len(req.Description) > 4096 {
		details = append(details, ErrorDetail{Field: "description", Reason: "at most 4096 characters"})
	}
	if len(req.AlertValue) > 512 {
		details = append(details, ErrorDetail{Field: "alert_value", Reason: "at most 512 characters"})
	}
	if len(req.SourceURL) > 2048 {
		details = append(details, ErrorDetail{Field: "source_url", Reason: "at most 2048 characters"})
	}
	if len(req.SilenceURL) > 4096 {
		details = append(details, ErrorDetail{Field: "silence_url", Reason: "at most 4096 characters"})
	}

	// Handle nil Labels map
	labels := req.Labels
	if labels == nil {
		labels = make(map[string]string)
	}

	if len(labels) > 64 {
		details = append(details, ErrorDetail{Field: "labels", Reason: "at most 64 entries"})
	}
	for k, v := range labels {
		if len(k) > 128 {
			details = append(details, ErrorDetail{Field: "labels." + k, Reason: "key at most 128 characters"})
		}
		if len(v) > 512 {
			details = append(details, ErrorDetail{Field: "labels." + k, Reason: "value at most 512 characters"})
		}
	}
	details = append(details, ValidateConditionReference(req.ConditionRef)...)

	return details
}

// ToCommonEvent converts a WebhookRequest to a CommonEvent
func (r *WebhookRequest) ToCommonEvent(source string, eventID string, fingerprint string) CommonEvent {
	occurredAt, err := time.Parse(time.RFC3339, r.OccurredAt)
	if err != nil {
		// Should not happen as validation passes, but handle gracefully
		occurredAt = time.Now().UTC()
	}
	// Normalize to UTC
	occurredAt = occurredAt.UTC()
	status := r.Status
	if status == "" {
		status = "firing"
	}
	return CommonEvent{
		ID:            eventID,
		Source:        source,
		SourceEventID: r.SourceEventID,
		Fingerprint:   fingerprint,
		Type:          r.Type,
		Timestamp:     r.OccurredAt,
		OccurredAt:    occurredAt,
		Service:       r.Service,
		Environment:   r.Environment,
		Severity:      r.Severity,
		Title:         r.Title,
		Status:        status,
		Summary:       r.Summary,
		Description:   r.Description,
		AlertValue:    r.AlertValue,
		SourceURL:     r.SourceURL,
		SilenceURL:    r.SilenceURL,
		Labels:        r.Labels,
		RawPayload:    r.RawPayload,
		ConditionRef:  r.ConditionRef,
		SchemaVersion: r.SchemaVersion,
	}
}

// GrafanaWebhookRequest represents the v1 grafana webhook request (adapted)
type GrafanaWebhookRequest struct {
	RuleName     string                 `json:"ruleName"`
	Timestamp    string                 `json:"timestamp,omitempty"`
	Status       string                 `json:"status,omitempty"`
	Fingerprint  string                 `json:"fingerprint,omitempty"`
	EvalMatches  []EvalMatch            `json:"evalMatches,omitempty"`
	Tags         map[string]string      `json:"tags,omitempty"`
	Annotations  map[string]string      `json:"annotations,omitempty"`
	SourceURL    string                 `json:"sourceURL,omitempty"`
	SilenceURL   string                 `json:"silenceURL,omitempty"`
	ConditionRef *ConditionReference    `json:"-"`
	RawPayload   map[string]interface{} `json:"-"`
}

// EvalMatch represents a grafana eval match
type EvalMatch struct {
	Time   string            `json:"time"`
	Value  string            `json:"value"`
	Metric map[string]string `json:"metric,omitempty"`
}

// metaLabels describe the alert, not the thing it is about. They are never the
// entity: "grafana_folder=Services" says where the rule is filed, and
// "send_to_pamawas=true" is routing.
var metaLabels = map[string]struct{}{
	"alertname":           {},
	"rulename":            {},
	"rule_uid":            {},
	"ruleuid":             {},
	"grafana_folder":      {},
	"send_to_pamawas":     {},
	"severity":            {},
	"__name__":            {},
	"fingerprint":         {},
	"grafana_fingerprint": {},
	"orgid":               {},
	"receiver":            {},
	"state":               {},
	"status":              {},
	"datasource":          {},
	"datasource_uid":      {},
	"panel":               {},
	"dashboard":           {},
	"team":                {},
	"contactpoint":        {},
	"group":               {},
	"version":             {},
}

// entityLabels are the label names that name what is broken, most specific
// first. Each tier lists the spellings in use across exporters, so the choice
// follows the semantics rather than one deployment's naming.
var entityLabels = [][]string{
	// A concrete endpoint or host.
	{"instance", "endpoint", "target", "address", "hostname", "host", "fqdn", "node", "server", "ip"},
	// A resource inside a host.
	{
		"pod", "container", "container_name", "ceph_daemon", "daemon", "process",
		"device", "disk", "mountpoint", "volume", "interface", "queue", "topic",
		"shard", "index", "table", "database", "db", "unit", "service_unit",
		"worker", "replica", "pool",
	},
	// A URL, when the rule monitors an HTTP endpoint.
	{"url", "uri", "route", "path"},
}

// ownerLabels name the logical owner of the thing that is broken. These are the
// names Prometheus and Loki actually carry, so they are the better query key.
//
// `cluster` is deliberately absent: it is grouping context, not an owner. It
// sat above `job` in the tier list, so a scrape-target alert resolved its
// service to "docker_cluster" and the report read "Services: docker_cluster"
// about a docker_cadvisor target.
var ownerLabels = [][]string{
	{"service", "service_name", "app", "app_kubernetes_io_name", "application", "component", "workload"},
	{"namespace", "environment", "env", "project", "site", "region", "zone"},
	{"job"},
}

// jobLabels name the scrape job, for the report's Job line.
var jobLabels = [][]string{{"job"}, {"namespace"}}

// firstLabelValue returns the value of the first label in the tiers that is
// present and non-empty. Tiers are tried in order, so a concrete endpoint beats
// a resource inside it, which beats a URL.
func firstLabelValue(tags map[string]string, tiers [][]string) string {
	for _, tier := range tiers {
		for _, name := range tier {
			if v := strings.TrimSpace(tags[name]); v != "" {
				return v
			}
		}
	}
	return ""
}

// describeLabels renders whatever labels the rule does carry, excluding the
// alert's own plumbing. It is the last resort for a rule whose labels match no
// known tier: a real label set is a better entity than an empty one.
func describeLabels(tags map[string]string) string {
	keys := make([]string, 0, len(tags))
	for k, v := range tags {
		if _, meta := metaLabels[k]; meta || strings.TrimSpace(v) == "" {
			continue
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return ""
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+tags[k])
	}
	return strings.Join(parts, ",")
}

// displayLabelExclusions are labels the alert card already renders as Target,
// Job or Service, or that only identify the source rule. Repeating them in the
// label list adds width without adding information.
var displayLabelExclusions = map[string]struct{}{
	"service":                {},
	"service_name":           {},
	"app":                    {},
	"app_kubernetes_io_name": {},
	"application":            {},
	"instance":               {},
	"job":                    {},
	"target":                 {},
	"__alert_rule_uid__":     {},
	// Routing/processing flags say how the notification was handled, not what
	// is broken.
	"actionable":                   {},
	"__alert_rule_namespace_uid__": {},
}

// AlertDisplayLabels returns the source labels worth showing a human in an
// alert or incident card: the workload and domain context (component, cluster,
// owner, namespace, pod, node, ...), minus the alert's own plumbing and the
// values already rendered as Target/Job/Service.
func AlertDisplayLabels(labels map[string]string) map[string]string {
	if len(labels) == 0 {
		return nil
	}
	out := make(map[string]string, len(labels))
	for k, v := range labels {
		if _, meta := metaLabels[k]; meta {
			continue
		}
		if _, duplicate := displayLabelExclusions[k]; duplicate {
			continue
		}
		if value := strings.TrimSpace(v); value != "" {
			out[k] = value
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ToWebhookRequest converts a Grafana webhook to a normalized WebhookRequest
func (g *GrafanaWebhookRequest) ToWebhookRequest() *WebhookRequest {
	var occurredAt string
	if g.Timestamp != "" {
		occurredAt = g.Timestamp
	} else if len(g.EvalMatches) > 0 && g.EvalMatches[0].Time != "" {
		occurredAt = g.EvalMatches[0].Time
	}

	// The monitored entity.
	//
	// Alert rules are written by hand against many data sources, so there is no
	// label that always names what is broken. Reading a fixed list of names
	// left every rule outside that list with no entity at all, and the report
	// card read "Pod Crash Looping on unknown".
	//
	// So the entity is derived rather than looked up: drop the labels that
	// describe the alert itself, then pick from whatever is left. Two tiers do
	// the picking, most specific first, each listing the spellings different
	// exporters use. A label nobody anticipated still resolves, because the
	// last resort is the remaining labels themselves, never the word "unknown".
	var target, service, job string
	if g.Tags != nil {
		target = firstLabelValue(g.Tags, entityLabels)
		service = firstLabelValue(g.Tags, ownerLabels)
		job = firstLabelValue(g.Tags, jobLabels)
	}
	// A rule that names only an owner (namespace, job) still has an entity: use
	// it as the target rather than leaving the card without one.
	if target == "" {
		target = service
	}
	// Correlation and enrichment key on the affected entity: the service when
	// the alert names one, otherwise the target it is about.
	if service == "" {
		service = target
	}
	if service == "" && len(g.Tags) > 0 {
		// Nothing matched a known tier, but the rule does carry labels. Use the
		// remaining ones so the entity is at least the real label set instead of
		// an empty string.
		service = describeLabels(g.Tags)
		target = service
	}

	severity := "warning"
	if g.Tags != nil {
		if s, ok := g.Tags["severity"]; ok {
			severity = s
		}
	}

	labels := make(map[string]string)
	if g.Tags != nil {
		for k, v := range g.Tags {
			if k != "service" && k != "severity" {
				labels[k] = v
			}
		}
	}
	if len(g.EvalMatches) > 0 && g.EvalMatches[0].Metric != nil {
		for k, v := range g.EvalMatches[0].Metric {
			if _, exists := labels[k]; !exists {
				labels[k] = v
			}
		}
	}
	if g.Fingerprint != "" {
		labels["grafana_fingerprint"] = g.Fingerprint
	}

	status := "firing"
	switch strings.ToLower(strings.TrimSpace(g.Status)) {
	case "alerting", "firing":
		status = "firing"
	case "ok", "resolved":
		status = "resolved"
	case "":
		// Older/custom Grafana payloads may omit status.
	default:
		status = g.Status
	}

	return &WebhookRequest{
		SchemaVersion: 1,
		Type:          "alert",
		OccurredAt:    occurredAt,
		Service:       service,
		Target:        target,
		Job:           job,
		Environment:   "production", // default, will be overridden by source config
		Severity:      severity,
		Title:         g.RuleName,
		Status:        status,
		Summary:       strings.TrimSpace(g.Annotations["summary"]),
		Description:   strings.TrimSpace(g.Annotations["description"]),
		AlertValue:    strings.TrimSpace(g.Annotations["value"]),
		SourceURL:     strings.TrimSpace(g.SourceURL),
		SilenceURL:    strings.TrimSpace(g.SilenceURL),
		Labels:        labels,
		RawPayload:    g.RawPayload,
		ConditionRef:  g.ConditionRef,
	}
}

// MarshalJSON implements custom JSON marshaling for WebhookRequest
func (r WebhookRequest) MarshalJSON() ([]byte, error) {
	type Alias WebhookRequest
	return json.Marshal(&struct {
		Alias
		Labels map[string]string `json:"labels,omitempty"`
	}{
		Alias:  Alias(r),
		Labels: r.Labels,
	})
}
