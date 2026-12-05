package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/rs/zerolog/log"

	"github.com/Pamawas/pamawas-ingest/config"
	"github.com/Pamawas/pamawas-ingest/metrics"
	"github.com/Pamawas/pamawas-ingest/models"
	"github.com/Pamawas/pamawas-ingest/service"
	"github.com/Pamawas/pamawas-ingest/utils"
)

// Handler holds dependencies for HTTP handlers
type Handler struct {
	db              *sql.DB
	cfg             config.Config
	metrics         *metrics.Metrics
	alertClient     *service.AlertClient
	circuitBreakers map[string]*service.CircuitBreaker
	cbMu            sync.Mutex
}

// NewHandler creates a new handler with dependencies
func NewHandler(db *sql.DB, cfg config.Config, m *metrics.Metrics) *Handler {
	h := &Handler{
		db:              db,
		cfg:             cfg,
		metrics:         m,
		circuitBreakers: make(map[string]*service.CircuitBreaker),
	}
	h.circuitBreakers["database"] = service.NewCircuitBreaker(cfg.CircuitBreakerFailureThreshold, cfg.CircuitBreakerResetTimeout)

	if cfg.ReporterURL != "" {
		h.alertClient = service.NewAlertClient(cfg.ReporterURL, cfg.ServiceToken, 10*time.Second, context.Background())
	}
	return h
}

// writeErrorResponse writes a standardized error response
func writeErrorResponse(w http.ResponseWriter, requestID string, statusCode int, code, message string, details []models.ErrorDetail) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	resp := models.WebhookResponse{
		RequestID: requestID,
		Error: &models.ErrorResponse{
			Code:    code,
			Message: message,
			Details: details,
		},
	}
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		log.Error().Err(err).Str("request_id", requestID).Msg("Failed to encode error response")
	}
}

// writeSuccessResponse writes a successful webhook response
func writeSuccessResponse(w http.ResponseWriter, requestID string, eventID string, duplicate bool) {
	w.Header().Set("Content-Type", "application/json")
	statusCode := http.StatusAccepted
	if duplicate {
		statusCode = http.StatusOK
	}
	w.WriteHeader(statusCode)
	resp := models.WebhookResponse{
		RequestID: requestID,
	}
	resp.Data.EventID = eventID
	resp.Data.Status = "accepted"
	resp.Data.Duplicate = duplicate
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		log.Error().Err(err).Str("request_id", requestID).Msg("Failed to encode success response")
	}
}

// validateContentType checks that the content type is application/json
func validateContentType(r *http.Request) bool {
	ct := r.Header.Get("Content-Type")
	return strings.HasPrefix(ct, "application/json")
}

// validateAuth checks webhook token authentication
func (h *Handler) validateAuth(r *http.Request, _ string) bool {
	if h.cfg.TestMode {
		return true
	}
	if h.cfg.WebhookToken == "" {
		return false
	}
	auth := r.Header.Get("Authorization")
	expected := "Bearer " + h.cfg.WebhookToken
	return auth == expected
}

// checkPreconditions runs common webhook validation checks
func (h *Handler) checkPreconditions(w http.ResponseWriter, requestID, endpoint string, r *http.Request) bool {
	if !validateContentType(r) {
		h.metrics.WebhookRequestsTotal.WithLabelValues(endpoint, "415").Inc()
		writeErrorResponse(w, requestID, http.StatusUnsupportedMediaType, "invalid_request", "Content-Type must be application/json", nil)
		return false
	}
	if !h.validateAuth(r, endpoint) {
		h.metrics.WebhookRequestsTotal.WithLabelValues(endpoint, "401").Inc()
		writeErrorResponse(w, requestID, http.StatusUnauthorized, "unauthorized", "Invalid or missing authentication", nil)
		return false
	}
	if r.ContentLength > h.cfg.MaxBodyBytes {
		h.metrics.WebhookRequestsTotal.WithLabelValues(endpoint, "413").Inc()
		writeErrorResponse(w, requestID, http.StatusRequestEntityTooLarge, "invalid_request", "Request body too large", nil)
		return false
	}
	return true
}

// parseJSONBody parses and validates the JSON request body
func (h *Handler) parseJSONBody(w http.ResponseWriter, requestID, endpoint string, r *http.Request, target any) bool {
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		h.metrics.WebhookRequestsTotal.WithLabelValues(endpoint, "400").Inc()
		writeErrorResponse(w, requestID, http.StatusBadRequest, "invalid_request", "Invalid JSON", nil)
		return false
	}
	if decoder.More() {
		h.metrics.WebhookRequestsTotal.WithLabelValues(endpoint, "400").Inc()
		writeErrorResponse(w, requestID, http.StatusBadRequest, "invalid_request", "Trailing data after JSON object", nil)
		return false
	}
	return true
}

// parseGrafanaPayload converts raw Grafana payload to normalized request
func parseGrafanaPayload(payload map[string]interface{}) *models.GrafanaWebhookRequest {
	grafanaReq := &models.GrafanaWebhookRequest{
		RawPayload: payload,
	}

	// Custom payload fields (Grafana 12+)
	extractCustomPayload(payload, grafanaReq)

	// Default payload fallback: extract from alerts array
	extractFromAlerts(payload, grafanaReq)

	// Annotations and links are read even when the identity fields are already
	// complete: summary/description are what the card shows to a human, and
	// they never live in the alert name.
	extractAlertContext(payload, grafanaReq)

	// Capture only the source-owned condition identity. This runs after the
	// normalizer has selected the alert instance represented by this event, so
	// grouped notifications are matched by that exact fingerprint rather than
	// guessed from alert order. Recovery semantics are evaluated later by the
	// Grafana adapter from current alert state.
	extractGrafanaConditionReference(payload, grafanaReq)

	return grafanaReq
}

// extractCustomPayload extracts fields from Grafana 12+ custom payload format.
func extractCustomPayload(payload map[string]interface{}, req *models.GrafanaWebhookRequest) {
	if ruleName, ok := payload["ruleName"].(string); ok {
		req.RuleName = ruleName
	}
	if timestamp, ok := payload["timestamp"].(string); ok {
		req.Timestamp = timestamp
	}
	if status, ok := payload["status"].(string); ok && status != "" {
		req.Status = status
	}
	if req.Status == "" {
		if state, ok := payload["state"].(string); ok {
			req.Status = state
		}
	}
	if evalMatches, ok := payload["evalMatches"].([]interface{}); ok {
		req.EvalMatches = parseEvalMatches(evalMatches)
	}
	if tags, ok := payload["tags"].(map[string]interface{}); ok {
		req.Tags = parseTags(tags)
	}
	if fingerprint, ok := payload["fingerprint"].(string); ok {
		req.Fingerprint = fingerprint
	}
}

func grafanaConditionAlert(payload map[string]interface{}, fingerprint string) map[string]interface{} {
	alerts, ok := payload["alerts"].([]interface{})
	if !ok || len(alerts) == 0 {
		return payload
	}
	if len(alerts) == 1 {
		if alert, ok := alerts[0].(map[string]interface{}); ok {
			return alert
		}
		return nil
	}
	if strings.TrimSpace(fingerprint) == "" {
		return nil
	}
	var selected map[string]interface{}
	for _, raw := range alerts {
		alert, ok := raw.(map[string]interface{})
		if !ok || strings.TrimSpace(stringValue(alert["fingerprint"])) != strings.TrimSpace(fingerprint) {
			continue
		}
		if selected != nil {
			return nil
		}
		selected = alert
	}
	return selected
}

func stringValue(value interface{}) string {
	if text, ok := value.(string); ok {
		return text
	}
	return ""
}

func positiveInt(value interface{}) int {
	switch typed := value.(type) {
	case float64:
		if typed > 0 && typed == float64(int(typed)) {
			return int(typed)
		}
	case int:
		if typed > 0 {
			return typed
		}
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(typed))
		if err == nil && parsed > 0 {
			return parsed
		}
	case json.Number:
		parsed, err := typed.Int64()
		if err == nil && parsed > 0 {
			return int(parsed)
		}
	}
	return 0
}

func grafanaRuleUID(alert map[string]interface{}) string {
	for _, key := range []string{"ruleUID", "ruleUid"} {
		if value := strings.TrimSpace(stringValue(alert[key])); value != "" {
			return value
		}
	}
	if labels, ok := alert["labels"].(map[string]interface{}); ok {
		return strings.TrimSpace(stringValue(labels["__alert_rule_uid__"]))
	}
	return ""
}

func extractGrafanaConditionReference(payload map[string]interface{}, req *models.GrafanaWebhookRequest) {
	alert := grafanaConditionAlert(payload, req.Fingerprint)
	if alert == nil {
		return
	}
	ruleUID := grafanaRuleUID(alert)
	fingerprint := strings.TrimSpace(stringValue(alert["fingerprint"]))
	if fingerprint == "" {
		fingerprint = strings.TrimSpace(req.Fingerprint)
	}
	orgID := positiveInt(alert["orgId"])
	if orgID == 0 {
		orgID = positiveInt(payload["orgId"])
	}
	if orgID == 0 {
		return
	}
	labels := map[string]string{}
	if rawLabels, ok := alert["labels"].(map[string]interface{}); ok {
		labels = parseTags(rawLabels)
	} else if rawTags, ok := payload["tags"].(map[string]interface{}); ok {
		labels = parseTags(rawTags)
	}
	ref := &models.ConditionReference{
		Version:      1,
		Source:       "grafana",
		Evaluator:    "managed_alerting",
		ResourceType: "alert_rule",
		ResourceID:   ruleUID,
		InstanceID:   fingerprint,
		TenantID:     strconv.Itoa(orgID),
		Labels:       labels,
	}
	if len(models.ValidateConditionReference(ref)) == 0 {
		req.ConditionRef = ref
	}
}

// extractFromAlerts extracts missing fields from the alerts array (default payload format).
func extractFromAlerts(payload map[string]interface{}, req *models.GrafanaWebhookRequest) {
	if hasCompleteGrafanaFields(req) {
		return
	}

	alert := firstGrafanaAlert(payload)
	if alert == nil {
		return
	}

	extractAlertStatus(alert, req)
	extractAlertFingerprint(alert, req)
	extractAlertTimestamp(alert, req)
	extractAlertRuleName(alert, req)
	extractAlertTags(alert, req)
}

func hasCompleteGrafanaFields(req *models.GrafanaWebhookRequest) bool {
	return req.Timestamp != "" && req.RuleName != "" && req.Tags != nil && req.Status != "" && req.Fingerprint != ""
}

// extractAlertContext pulls the alert's human-facing annotation text and its
// link to the source rule.
//
// Grafana separates the rule's identity (`alertname`, which pamawas already
// stores as Title) from what the rule observed (`annotations.summary`,
// `annotations.description`, `annotations.value`). The latter is the part a
// reader can act on, and it exists on every real payload — in `alerts[].annotations`
// for the standard webhook and in `commonAnnotations` when a notification
// groups several alert instances.
func extractAlertContext(payload map[string]interface{}, req *models.GrafanaWebhookRequest) {
	alert := grafanaConditionAlert(payload, req.Fingerprint)
	if alert == nil {
		return
	}

	if req.Annotations == nil {
		if annotations, ok := alert["annotations"].(map[string]interface{}); ok {
			req.Annotations = parseTags(annotations)
		}
	}
	if len(req.Annotations) == 0 {
		if common, ok := payload["commonAnnotations"].(map[string]interface{}); ok {
			req.Annotations = parseTags(common)
		}
	}
	if len(req.Annotations) == 0 {
		if annotations, ok := payload["annotations"].(map[string]interface{}); ok {
			req.Annotations = parseTags(annotations)
		}
	}

	if req.SourceURL == "" {
		req.SourceURL = strings.TrimSpace(stringValue(alert["generatorURL"]))
	}
	if req.SourceURL == "" {
		req.SourceURL = strings.TrimSpace(stringValue(payload["generatorURL"]))
	}
	if req.SilenceURL == "" {
		req.SilenceURL = strings.TrimSpace(stringValue(alert["silenceURL"]))
	}
	if req.SilenceURL == "" {
		req.SilenceURL = strings.TrimSpace(stringValue(payload["silenceURL"]))
	}
}

func firstGrafanaAlert(payload map[string]interface{}) map[string]interface{} {
	alerts, ok := payload["alerts"].([]interface{})
	if !ok || len(alerts) == 0 {
		return nil
	}
	alert, ok := alerts[0].(map[string]interface{})
	if !ok {
		return nil
	}
	return alert
}

func extractAlertStatus(alert map[string]interface{}, req *models.GrafanaWebhookRequest) {
	if req.Status == "" {
		if status, ok := alert["status"].(string); ok {
			req.Status = status
		}
	}
}

func extractAlertFingerprint(alert map[string]interface{}, req *models.GrafanaWebhookRequest) {
	if req.Fingerprint == "" {
		if fingerprint, ok := alert["fingerprint"].(string); ok {
			req.Fingerprint = fingerprint
		}
	}
}

func extractAlertTimestamp(alert map[string]interface{}, req *models.GrafanaWebhookRequest) {
	if req.Timestamp == "" {
		req.Timestamp = alertTimestamp(alert, req.Status)
	}
}

func alertTimestamp(alert map[string]interface{}, status string) string {
	if strings.EqualFold(strings.TrimSpace(status), "resolved") || strings.EqualFold(strings.TrimSpace(status), "ok") {
		if endsAt, ok := alert["endsAt"].(string); ok && endsAt != "" {
			return endsAt
		}
	}
	if startsAt, ok := alert["startsAt"].(string); ok {
		return startsAt
	}
	return ""
}

func extractAlertRuleName(alert map[string]interface{}, req *models.GrafanaWebhookRequest) {
	if req.RuleName == "" {
		if labels, ok := alert["labels"].(map[string]interface{}); ok {
			if alertName, ok := labels["alertname"].(string); ok {
				req.RuleName = alertName
			}
		}
		if req.RuleName == "" {
			if annotations, ok := alert["annotations"].(map[string]interface{}); ok {
				if summary, ok := annotations["summary"].(string); ok {
					req.RuleName = summary
				}
			}
		}
	}
}

func extractAlertTags(alert map[string]interface{}, req *models.GrafanaWebhookRequest) {
	if req.Tags == nil {
		if labels, ok := alert["labels"].(map[string]interface{}); ok {
			req.Tags = parseTags(labels)
		}
	}
}

// parseEvalMatches extracts eval matches from Grafana payload
func parseEvalMatches(evalMatches []interface{}) []models.EvalMatch {
	var matches []models.EvalMatch
	for _, em := range evalMatches {
		if emMap, ok := em.(map[string]interface{}); ok {
			match := models.EvalMatch{}
			if t, ok := emMap["time"].(string); ok {
				match.Time = t
			}
			if v, ok := emMap["value"].(string); ok {
				match.Value = v
			}
			if metric, ok := emMap["metric"].(map[string]interface{}); ok {
				match.Metric = make(map[string]string)
				for k, v := range metric {
					if str, ok := v.(string); ok {
						match.Metric[k] = str
					}
				}
			}
			matches = append(matches, match)
		}
	}
	return matches
}

// parseTags extracts tags from Grafana payload
func parseTags(tags map[string]interface{}) map[string]string {
	result := make(map[string]string)
	if tags == nil {
		return result
	}
	for k, v := range tags {
		if str, ok := v.(string); ok {
			result[k] = str
		}
	}
	return result
}

// validateGrafanaRequest validates required fields in the converted webhook request.
//
// The service is deliberately NOT required. Grafana's default alerting payload
// names no service: its labels carry the target (`instance`) and scrape job
// (`job`), and some alerts carry neither. Requiring a service forced a fake
// "grafana" value, which then propagated into every alert and incident as if
// Grafana itself were the affected service. The alert name is the identity
// Grafana always provides, so that is what we require.
func (h *Handler) validateGrafanaRequest(w http.ResponseWriter, requestID, endpoint string, webhookReq *models.WebhookRequest) bool {
	if webhookReq.OccurredAt == "" {
		h.metrics.WebhookRequestsTotal.WithLabelValues(endpoint, "422").Inc()
		writeErrorResponse(w, requestID, http.StatusUnprocessableEntity, "invalid_request", "Missing timestamp",
			[]models.ErrorDetail{{Field: "timestamp", Reason: "required"}})
		return false
	}
	if webhookReq.Title == "" {
		h.metrics.WebhookRequestsTotal.WithLabelValues(endpoint, "422").Inc()
		writeErrorResponse(w, requestID, http.StatusUnprocessableEntity, "invalid_request", "Missing alert name",
			[]models.ErrorDetail{{Field: "ruleName", Reason: "required (the alert's identity)"}})
		return false
	}
	return true
}

// handleProcessEventError converts processEvent errors to HTTP responses
func (h *Handler) handleProcessEventError(w http.ResponseWriter, requestID string, err error, _ string) {
	if err == utils.ErrStillProcessing || strings.Contains(err.Error(), "conflict") {
		writeErrorResponse(w, requestID, http.StatusConflict, "conflict", "Idempotency key conflict: same key with different request",
			[]models.ErrorDetail{{Field: "X-Idempotency-Key", Reason: "conflict: same key with different request"}})
		return
	}
	if validationErr, ok := err.(*models.ValidationError); ok {
		writeErrorResponse(w, requestID, http.StatusUnprocessableEntity, "invalid_request", "request validation failed", validationErr.Details)
		return
	}
	writeErrorResponse(w, requestID, http.StatusInternalServerError, "internal_error", "Internal server error", nil)
}

// processEvent handles the common event processing logic
func (h *Handler) processEvent(ctx context.Context, requestID, source string, req *models.WebhookRequest, idempotencyKey string) (string, bool, error) {
	endpoint := source
	start := time.Now()

	// Reject events with timestamps in the future (clock skew)
	if req.OccurredAt != "" {
		if occurredAt, err := time.Parse(time.RFC3339, req.OccurredAt); err == nil && occurredAt.After(time.Now().Add(5*time.Minute)) {
			h.metrics.WebhookRequestsTotal.WithLabelValues(endpoint, "422").Inc()
			return "", false, &models.ValidationError{Details: []models.ErrorDetail{{Field: "occurred_at", Reason: "must not be in the future"}}}
		}
	}

	if details := models.ValidateWebhookRequest(req); len(details) > 0 {
		h.metrics.WebhookRequestsTotal.WithLabelValues(endpoint, "422").Inc()
		return "", false, &models.ValidationError{Details: details}
	}

	eventID := uuid.NewString()

	fingerprint := ""
	if req.SourceEventID == "" {
		fingerprint = utils.GenerateFingerprint(req)
	}

	var ikey string
	if idempotencyKey != "" {
		ikey = idempotencyKey
	} else if req.SourceEventID != "" {
		ikey = utils.GenerateIdempotencyKey(source, req.SourceEventID)
	} else {
		ikey = utils.GenerateIdempotencyKeyFromFingerprint(source, fingerprint)
	}

	// Circuit breaker: reject if the database dependency is open
	if !h.circuitBreakerFor().Allow() {
		h.metrics.WebhookRequestsTotal.WithLabelValues(endpoint, "503").Inc()
		h.metrics.CircuitBreakerState.WithLabelValues("database").Set(1)
		return "", false, &models.ValidationError{Details: []models.ErrorDetail{{Field: "database", Reason: "circuit breaker open"}}}
	}

	// Check idempotency
	existingEventID, duplicate, conflict, err := utils.CheckIdempotency(ctx, h.db, "ingest", source, ikey, req)
	if err != nil {
		if utils.IsConflict(err) {
			h.metrics.WebhookRequestsTotal.WithLabelValues(endpoint, "409").Inc()
			return "", false, err
		}
		h.metrics.CircuitBreakerFailures.WithLabelValues("database").Inc()
		h.metrics.CircuitBreakerState.WithLabelValues("database").Set(1)
		h.metrics.WebhookRequestsTotal.WithLabelValues(endpoint, "500").Inc()
		log.Error().Err(err).Str("request_id", requestID).Str("event_id", eventID).Msg("Error checking idempotency")
		return "", false, err
	}
	h.metrics.CircuitBreakerState.WithLabelValues("database").Set(0)
	h.circuitBreakerFor().OnSuccess()

	if duplicate {
		h.metrics.WebhookRequestsTotal.WithLabelValues(endpoint, "200").Inc()
		h.metrics.IdempotencyHitTotal.WithLabelValues(endpoint).Inc()
		h.metrics.EventsProcessedTotal.Inc()
		h.metrics.WebhookRequestDuration.WithLabelValues(endpoint).Observe(time.Since(start).Seconds())
		return existingEventID, true, nil
	}

	if conflict {
		h.metrics.WebhookRequestsTotal.WithLabelValues(endpoint, "409").Inc()
		h.metrics.IdempotencyConflictTotal.WithLabelValues(endpoint).Inc()
		return "", false, utils.ErrStillProcessing // will be converted to 409
	}

	// Convert to common event
	event := req.ToCommonEvent(source, eventID, fingerprint)

	// Insert into events table with metrics
	dbStart := time.Now()
	labelsJSON, err := json.Marshal(event.Labels)
	if err != nil {
		h.metrics.WebhookRequestsTotal.WithLabelValues(endpoint, "500").Inc()
		log.Error().Err(err).Str("event_id", eventID).Msg("Error marshaling labels")
		return "", false, err
	}
	rawPayloadJSON, err := json.Marshal(event.RawPayload)
	if err != nil {
		h.metrics.WebhookRequestsTotal.WithLabelValues(endpoint, "500").Inc()
		log.Error().Err(err).Str("event_id", eventID).Msg("Error marshaling raw payload")
		return "", false, err
	}
	var conditionRefJSON []byte
	if event.ConditionRef != nil {
		conditionRefJSON, err = json.Marshal(event.ConditionRef)
		if err != nil {
			h.metrics.WebhookRequestsTotal.WithLabelValues(endpoint, "500").Inc()
			log.Error().Err(err).Str("event_id", eventID).Msg("Error marshaling condition reference")
			return "", false, err
		}
	}
	var sourceEventID *string
	if event.SourceEventID != "" {
		sourceEventID = &event.SourceEventID
	}
	var fingerprintVal *string
	if event.Fingerprint != "" {
		fingerprintVal = &event.Fingerprint
	}

	_, err = h.db.ExecContext(ctx,
		`INSERT INTO events (id, source, source_event_id, fingerprint, type, occurred_at, service, environment, severity, title, status, alert_summary, alert_description, alert_value, alert_source_url, alert_silence_url, labels, raw_payload, condition_ref, schema_version)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20)`,
		event.ID, event.Source, sourceEventID, fingerprintVal, event.Type, event.OccurredAt,
		event.Service, event.Environment, event.Severity, event.Title, event.Status,
		event.Summary, event.Description, event.AlertValue, event.SourceURL, event.SilenceURL,
		labelsJSON, rawPayloadJSON, conditionRefJSON, event.SchemaVersion,
	)
	h.metrics.DBWriteDuration.Observe(time.Since(dbStart).Seconds())

	if err != nil {
		h.circuitBreakerFor().OnFailure()
		if isUniqueViolation(err) {
			if existingID, duplicate := h.handleUniqueViolation(ctx, endpoint, source, ikey, event, start); duplicate {
				return existingID, true, nil
			}
		}
		h.metrics.WebhookRequestsTotal.WithLabelValues(endpoint, "500").Inc()
		log.Error().Err(err).Str("event_id", eventID).Msg("Error inserting event")
		return "", false, err
	}
	h.circuitBreakerFor().OnSuccess()

	// Mark idempotency as completed
	if err := utils.CompleteIdempotency(ctx, h.db, "ingest", source, ikey, eventID); err != nil {
		log.Error().Err(err).Str("event_id", eventID).Msg("Failed to complete idempotency record")
		// Non-fatal, event was inserted
	}

	h.metrics.EventsProcessedTotal.Inc()
	h.metrics.WebhookRequestsTotal.WithLabelValues(endpoint, "202").Inc()
	h.metrics.WebhookRequestDuration.WithLabelValues(endpoint).Observe(time.Since(start).Seconds())

	log.Info().
		Str("event_id", eventID).
		Str("service", event.Service).
		Str("title", event.Title).
		Bool("duplicate", false).
		Msg("Webhook processed successfully")

	return eventID, false, nil
}

// GrafanaWebhook handles Grafana alert webhook payload
func (h *Handler) GrafanaWebhook(w http.ResponseWriter, r *http.Request) {
	requestID := uuid.New().String()[:8]
	endpoint := "grafana"

	if !h.checkPreconditions(w, requestID, endpoint, r) {
		return
	}

	var payload map[string]interface{}
	if !h.parseJSONBody(w, requestID, endpoint, r, &payload) {
		return
	}

	grafanaReq := parseGrafanaPayload(payload)
	webhookReq := grafanaReq.ToWebhookRequest()

	if !h.validateGrafanaRequest(w, requestID, endpoint, webhookReq) {
		return
	}

	// Get idempotency key from header
	idempotencyKey := r.Header.Get("X-Idempotency-Key")

	// Process event
	eventID, duplicate, err := h.processEvent(r.Context(), requestID, "grafana", webhookReq, idempotencyKey)
	if err != nil {
		h.handleProcessEventError(w, requestID, err, idempotencyKey)
		return
	}

	// Forward event-driven alerts: a firing event triggers the immediate
	// high-severity alert, a resolved event the alert-resolved message. The
	// reporter owns severity gating and one-shot deduplication.
	if !duplicate {
		h.ForwardEventToReporter(eventID, webhookReq)
	}

	writeSuccessResponse(w, requestID, eventID, duplicate)
}

// GenericWebhook processes a generic JSON webhook and normalizes it
func (h *Handler) GenericWebhook(w http.ResponseWriter, r *http.Request) {
	requestID := uuid.New().String()[:8]
	endpoint := "generic"

	if !h.checkPreconditions(w, requestID, endpoint, r) {
		return
	}

	var req models.WebhookRequest
	if !h.parseJSONBody(w, requestID, endpoint, r, &req) {
		return
	}

	// Generic callers own their payload shape, so they must name the affected
	// service. (Grafana's default alerting payload cannot, and is accepted
	// without one on the Grafana path.)
	if req.Service == "" {
		h.metrics.WebhookRequestsTotal.WithLabelValues(endpoint, "422").Inc()
		writeErrorResponse(w, requestID, http.StatusUnprocessableEntity, "invalid_request", "Missing service",
			[]models.ErrorDetail{{Field: "service", Reason: "required"}})
		return
	}

	// Get idempotency key from header
	idempotencyKey := r.Header.Get("X-Idempotency-Key")

	// Process event
	eventID, duplicate, err := h.processEvent(r.Context(), requestID, "generic", &req, idempotencyKey)
	if err != nil {
		h.handleProcessEventError(w, requestID, err, idempotencyKey)
		return
	}

	// Forward event-driven alerts (same semantics as the Grafana path).
	if !duplicate {
		h.ForwardEventToReporter(eventID, &req)
	}

	writeSuccessResponse(w, requestID, eventID, duplicate)
}

// HealthHandler handles health check requests
func (h *Handler) HealthHandler(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()

	if err := h.db.PingContext(ctx); err != nil {
		h.metrics.DBConnectionErrors.Inc()
		log.Error().Err(err).Msg("Health check failed: database connection")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		if err := json.NewEncoder(w).Encode(models.HealthResponse{
			Status: "unhealthy",
			Error:  "database connection failed",
		}); err != nil {
			log.Error().Err(err).Msg("Failed to encode health response")
		}
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(models.HealthResponse{
		Status:    "healthy",
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		log.Error().Err(err).Msg("Failed to encode health response")
	}
}

// ReadyHandler handles readiness check requests
func (h *Handler) ReadyHandler(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()

	if err := h.db.PingContext(ctx); err != nil {
		log.Error().Err(err).Msg("Readiness check failed: database not ready")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		if err := json.NewEncoder(w).Encode(models.ReadyResponse{
			Status: "not ready",
			Error:  "database not ready",
		}); err != nil {
			log.Error().Err(err).Msg("Failed to encode ready response")
		}
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(models.ReadyResponse{Status: "ready"}); err != nil {
		log.Error().Err(err).Msg("Failed to encode ready response")
	}
}

// MetricsHandler returns the Prometheus metrics handler
func (h *Handler) MetricsHandler() http.Handler {
	return promhttp.Handler()
}

func (h *Handler) handleUniqueViolation(ctx context.Context, endpoint, source, ikey string, event models.CommonEvent, start time.Time) (string, bool) {
	var existingID string
	var queryErr error
	if event.SourceEventID != "" {
		queryErr = h.db.QueryRowContext(ctx, "SELECT id FROM events WHERE source = $1 AND source_event_id = $2", event.Source, event.SourceEventID).Scan(&existingID)
	} else if event.Fingerprint != "" {
		queryErr = h.db.QueryRowContext(ctx, "SELECT id FROM events WHERE source = $1 AND fingerprint = $2 AND occurred_at = $3", event.Source, event.Fingerprint, event.OccurredAt).Scan(&existingID)
	}
	if queryErr != nil || existingID == "" {
		return "", false
	}

	if compErr := utils.CompleteIdempotency(ctx, h.db, "ingest", source, ikey, existingID); compErr != nil {
		log.Warn().Err(compErr).Str("event_id", existingID).Msg("Failed to complete idempotency record for duplicate event")
	}

	h.metrics.EventsProcessedTotal.Inc()
	h.metrics.WebhookRequestsTotal.WithLabelValues(endpoint, "200").Inc()
	h.metrics.WebhookRequestDuration.WithLabelValues(endpoint).Observe(time.Since(start).Seconds())
	log.Info().
		Str("event_id", existingID).
		Str("service", event.Service).
		Str("title", event.Title).
		Bool("duplicate", true).
		Msg("Duplicate event recognized via unique constraint")
	return existingID, true
}

// circuitBreakerFor returns the DB circuit breaker seeded at construction.
func (h *Handler) circuitBreakerFor() *service.CircuitBreaker {
	h.cbMu.Lock()
	defer h.cbMu.Unlock()
	return h.circuitBreakers["database"]
}

// severityRank maps a severity to its ordering (matches the reporter and
// scheduler). Unknown severities rank 0, below every valid level.
func severityRank(severity string) int {
	switch strings.ToLower(severity) {
	case "unknown":
		// The absence of a severity, and the rank of the "unknown" threshold.
		// It sits below debug so that threshold admits every event.
		return 0
	case "debug":
		return 1
	case "info":
		return 2
	case "warning":
		return 3
	case "high":
		return 4
	case "critical":
		return 5
	default:
		return 0
	}
}

// ForwardEventToReporter forwards an event-driven alert to the reporter the
// moment the event is persisted:
//
//   - firing   -> immediate high-severity alert (/api/v1/alerts)
//   - resolved -> alert-resolved message (/api/v1/alerts/resolved)
//
// It deliberately does NOT wait for the correlator. The incident does not exist
// yet — the correlator creates it on its own cycle — and blocking on that made
// immediate alerts arrive up to a minute late, or get dropped entirely when the
// cycle ran past the wait. The alert is built from the event's own details; the
// incident-scoped follow-up report is the scheduler's job later.
//
// Only events at or above HIGH_SEVERITY_THRESHOLD are forwarded (default
// "high" => high/critical); the reporter re-checks the same threshold.
func (h *Handler) ForwardEventToReporter(eventID string, webhookReq *models.WebhookRequest) {
	if h.alertClient == nil {
		return
	}
	if severityRank(webhookReq.Severity) < severityRank(h.cfg.HighSeverityThreshold) {
		log.Debug().
			Str("event_id", eventID).
			Str("severity", webhookReq.Severity).
			Str("threshold", h.cfg.HighSeverityThreshold).
			Msg("Event severity below threshold; skipping alert forward")
		return
	}

	var sendAsync func(payload service.AlertPayload)
	switch webhookReq.Status {
	case "firing":
		sendAsync = h.alertClient.SendAlertAsync
	case "resolved":
		sendAsync = h.alertClient.SendResolveAlertAsync
	default:
		return
	}

	payload := service.AlertPayload{
		RequestID:       webhookReq.SourceEventID,
		ContractVersion: 1,
		Title:           webhookReq.Title,
		Severity:        webhookReq.Severity,
		Environment:     webhookReq.Environment,
		Services:        webhookReq.Service,
		Target:          webhookReq.Target,
		Job:             webhookReq.Job,
		StartedAt:       webhookReq.OccurredAt,
		Summary:         webhookReq.Summary,
		Description:     webhookReq.Description,
		AlertValue:      webhookReq.AlertValue,
		SourceURL:       webhookReq.SourceURL,
		SilenceURL:      webhookReq.SilenceURL,
		Labels:          models.AlertDisplayLabels(webhookReq.Labels),
		DedupKey:        alertDedupKey(webhookReq),
	}
	if payload.RequestID == "" {
		payload.RequestID = eventID
	}
	if payload.Title == "" {
		payload.Title = webhookReq.Service
	}

	sendAsync(payload)
	log.Info().
		Str("event_id", eventID).
		Str("status", webhookReq.Status).
		Str("severity", webhookReq.Severity).
		Msg("Alert forwarded to reporter")
}

// alertDedupKey identifies the alerting condition across Grafana re-fires.
//
// Grafana re-sends the same alert every evaluation interval. The fingerprint is
// stable for a given alert definition/labels, so it collapses repeats into one
// notification; when the alert resolves, the reporter releases the claim and a
// later re-fire alerts again.
func alertDedupKey(req *models.WebhookRequest) string {
	if fp := req.Labels["grafana_fingerprint"]; fp != "" {
		return "grafana:" + fp
	}
	if req.SourceEventID != "" {
		return "event:" + req.SourceEventID
	}
	// No fingerprint and no source id: the alert's own name is the only stable
	// identity, and it is the same identity the correlator groups on.
	if req.Service == "" {
		return "alert:" + req.Title
	}
	return "service:" + req.Service + ":" + req.Title
}

// RecoverStalledIdempotencyHandler reclaims idempotency records stuck in "processing" past expiration.
func (h *Handler) RecoverStalledIdempotencyHandler(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	n, err := utils.RecoverStalledIdempotency(ctx, h.db, "ingest")
	if err != nil {
		h.metrics.WebhookRequestsTotal.WithLabelValues("retry-stalled-idempotency", "500").Inc()
		writeErrorResponse(w, "retry-stalled-idempotency", http.StatusInternalServerError, "internal_error", "failed to recover stalled idempotency records", nil)
		return
	}
	h.metrics.StalledIdempotencyTotal.Add(float64(n))
	h.metrics.WebhookRequestsTotal.WithLabelValues("retry-stalled-idempotency", "200").Inc()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(map[string]interface{}{
		"recovered": n,
		"audience":  "ingest",
	}); err != nil {
		log.Error().Err(err).Msg("Failed to encode stalled idempotency recovery response")
	}
}

func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	var pqErr *pq.Error
	if errors.As(err, &pqErr) && pqErr.Code == "23505" {
		return true
	}
	errMsg := err.Error()
	return strings.Contains(errMsg, "unique constraint") || strings.Contains(errMsg, "duplicate key")
}
