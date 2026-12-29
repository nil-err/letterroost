package httpapi

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/webhook"
)

type webhookSubscriptionDTO struct {
	TargetType          string    `json:"target_type"`
	SCMaxTags           []string  `json:"scmax_tags"`
	ID                  string    `json:"id"`
	Name                string    `json:"name"`
	URL                 string    `json:"url"`
	HasSecret           bool      `json:"has_secret"`
	Enabled             bool      `json:"enabled"`
	Events              []string  `json:"events"`
	AccountFilter       []string  `json:"account_filter"`
	AccountExclude      []string  `json:"account_exclude"`
	FolderFilter        []string  `json:"folder_filter"`
	KeywordFilter       string    `json:"keyword_filter"`
	BodyMode            string    `json:"body_mode"`
	IncludeWorkAccounts bool      `json:"include_work_accounts"`
	WorkBodyMode        string    `json:"work_body_mode"`
	CreatedAt           time.Time `json:"created_at"`
	UpdatedAt           time.Time `json:"updated_at"`
}

func parseJSONStringList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{}
	}
	var list []string
	if err := json.Unmarshal([]byte(raw), &list); err != nil || list == nil {
		return []string{}
	}
	return list
}

func toWebhookSubscriptionDTO(sub *db.WebhookSubscription) webhookSubscriptionDTO {
	workMode := sub.WorkBodyMode
	if workMode == "" {
		workMode = db.WebhookBodyModeMetadataOnly
	}
	return webhookSubscriptionDTO{
		TargetType:          sub.TargetType,
		SCMaxTags:           parseJSONStringList(sub.SCMaxTagsJSON),
		ID:                  sub.ID,
		Name:                sub.Name,
		URL:                 sub.URL,
		HasSecret:           strings.TrimSpace(sub.EncryptedSecret) != "",
		Enabled:             sub.Enabled,
		Events:              parseJSONStringList(sub.EventsJSON),
		AccountFilter:       parseJSONStringList(sub.AccountFilterJSON),
		AccountExclude:      parseJSONStringList(sub.AccountExcludeJSON),
		FolderFilter:        parseJSONStringList(sub.FolderFilterJSON),
		KeywordFilter:       sub.KeywordFilter,
		BodyMode:            sub.BodyMode,
		IncludeWorkAccounts: sub.IncludeWorkAccounts,
		WorkBodyMode:        workMode,
		CreatedAt:           sub.CreatedAt,
		UpdatedAt:           sub.UpdatedAt,
	}
}

type webhookDeliveryDTO struct {
	ID               string     `json:"id"`
	SubscriptionID   string     `json:"subscription_id"`
	SubscriptionName string     `json:"subscription_name,omitempty"`
	EventID          string     `json:"event_id"`
	EventType        string     `json:"event_type"`
	MessageID        string     `json:"message_id,omitempty"`
	AccountID        string     `json:"account_id,omitempty"`
	AccountName      string     `json:"account_name,omitempty"`
	Status           string     `json:"status"`
	Attempts         int        `json:"attempts"`
	LastStatusCode   int        `json:"last_status_code"`
	LastError        string     `json:"last_error,omitempty"`
	LastResponseBody string     `json:"last_response_body,omitempty"`
	NextRetryAt      *time.Time `json:"next_retry_at,omitempty"`
	DeliveredAt      *time.Time `json:"delivered_at,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

func toWebhookDeliveryDTO(d *db.WebhookDelivery, subName, accName string) webhookDeliveryDTO {
	return webhookDeliveryDTO{
		ID:               d.ID,
		SubscriptionID:   d.SubscriptionID,
		SubscriptionName: subName,
		EventID:          d.EventID,
		EventType:        d.EventType,
		MessageID:        d.MessageID,
		AccountID:        d.AccountID,
		AccountName:      accName,
		Status:           d.Status,
		Attempts:         d.Attempts,
		LastStatusCode:   d.LastStatusCode,
		LastError:        d.LastError,
		LastResponseBody: d.LastResponseBody,
		NextRetryAt:      d.NextRetryAt,
		DeliveredAt:      d.DeliveredAt,
		CreatedAt:        d.CreatedAt,
		UpdatedAt:        d.UpdatedAt,
	}
}

type webhookSubscriptionUpsertRequest struct {
	TargetType          *string  `json:"target_type"`
	SCMaxTags           []string `json:"scmax_tags"`
	Name                string   `json:"name"`
	URL                 string   `json:"url"`
	Secret              string   `json:"secret"`
	RotateSecret        bool     `json:"rotate_secret"`
	Enabled             *bool    `json:"enabled"`
	Events              []string `json:"events"`
	AccountFilter       []string `json:"account_filter"`
	AccountExclude      []string `json:"account_exclude"`
	FolderFilter        []string `json:"folder_filter"`
	KeywordFilter       *string  `json:"keyword_filter"`
	BodyMode            string   `json:"body_mode"`
	IncludeWorkAccounts *bool    `json:"include_work_accounts"`
	WorkBodyMode        string   `json:"work_body_mode"`
}

func cleanTrimmedList(items []string) []string {
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		v := strings.TrimSpace(item)
		if v == "" {
			continue
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

func (s *Server) validateWebhookURL(rawURL string) error {
	if s.webhookWorker != nil {
		return s.webhookWorker.ValidateSubscriptionURL(rawURL)
	}
	_, err := webhook.ValidateURL(rawURL, webhook.DefaultSSRFPolicy())
	return err
}

func (s *Server) handleListWebhooks(w http.ResponseWriter, r *http.Request) {
	subs, err := db.ListWebhookSubscriptions(r.Context(), s.store.DB())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list webhook subscriptions")
		return
	}
	out := make([]webhookSubscriptionDTO, 0, len(subs))
	for _, sub := range subs {
		out = append(out, toWebhookSubscriptionDTO(sub))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"webhooks":               out,
		"supported_events":       webhook.SupportedEvents,
		"supported_target_types": []string{db.WebhookTargetTypeGeneric, db.WebhookTargetTypeSCMax},
	})
}

func (s *Server) handleCreateWebhook(w http.ResponseWriter, r *http.Request) {
	if s.cipher == nil {
		writeError(w, http.StatusInternalServerError, "encryption cipher is not configured")
		return
	}
	var req webhookSubscriptionUpsertRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	events, err := webhook.ValidateEvents(req.Events)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	bodyMode, err := webhook.ValidateBodyMode(req.BodyMode)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	workBodyMode, err := webhook.ValidateWorkBodyMode(req.WorkBodyMode)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	folderFilters := make([]string, 0, len(req.FolderFilter))
	for _, fp := range cleanTrimmedList(req.FolderFilter) {
		cleanFP, ferr := db.CleanFolderPath(fp)
		if ferr != nil {
			writeError(w, http.StatusBadRequest, "invalid folder_filter: "+ferr.Error())
			return
		}
		folderFilters = append(folderFilters, cleanFP)
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	includeWork := false
	if req.IncludeWorkAccounts != nil {
		includeWork = *req.IncludeWorkAccounts
	}

	eventsJSON, _ := json.Marshal(events)
	accFilterJSON, _ := json.Marshal(cleanTrimmedList(req.AccountFilter))
	accExcludeJSON, _ := json.Marshal(cleanTrimmedList(req.AccountExclude))
	folderFilterJSON, _ := json.Marshal(folderFilters)

	kwFilter := ""
	if req.KeywordFilter != nil {
		kwFilter = strings.TrimSpace(*req.KeywordFilter)
	}

	now := s.now().UTC()
	sub := &db.WebhookSubscription{
		Name:                name,
		Enabled:             enabled,
		EventsJSON:          string(eventsJSON),
		AccountFilterJSON:   string(accFilterJSON),
		AccountExcludeJSON:  string(accExcludeJSON),
		FolderFilterJSON:    string(folderFilterJSON),
		KeywordFilter:       kwFilter,
		BodyMode:            bodyMode,
		IncludeWorkAccounts: includeWork,
		WorkBodyMode:        workBodyMode,
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	revealedSecret, status, err := s.configureWebhookTarget(sub, req)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	if err := db.CreateWebhookSubscription(r.Context(), s.store.DB(), sub); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create webhook subscription")
		return
	}

	resp := map[string]any{"webhook": toWebhookSubscriptionDTO(sub)}
	if revealedSecret != "" {
		resp["secret"] = revealedSecret
	}
	writeJSON(w, http.StatusCreated, resp)
}

func (s *Server) handleUpdateWebhook(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	existing, err := db.GetWebhookSubscriptionByID(ctx, s.store.DB(), id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "webhook subscription not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to load webhook subscription")
		return
	}

	var req webhookSubscriptionUpsertRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}

	if name := strings.TrimSpace(req.Name); name != "" {
		existing.Name = name
	}
	if req.Enabled != nil {
		existing.Enabled = *req.Enabled
	}
	if req.Events != nil {
		events, err := webhook.ValidateEvents(req.Events)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		b, _ := json.Marshal(events)
		existing.EventsJSON = string(b)
	}
	if req.AccountFilter != nil {
		b, _ := json.Marshal(cleanTrimmedList(req.AccountFilter))
		existing.AccountFilterJSON = string(b)
	}
	if req.AccountExclude != nil {
		b, _ := json.Marshal(cleanTrimmedList(req.AccountExclude))
		existing.AccountExcludeJSON = string(b)
	}
	if req.FolderFilter != nil {
		cleaned := make([]string, 0, len(req.FolderFilter))
		for _, fp := range cleanTrimmedList(req.FolderFilter) {
			cleanFP, ferr := db.CleanFolderPath(fp)
			if ferr != nil {
				writeError(w, http.StatusBadRequest, "invalid folder_filter: "+ferr.Error())
				return
			}
			cleaned = append(cleaned, cleanFP)
		}
		b, _ := json.Marshal(cleaned)
		existing.FolderFilterJSON = string(b)
	}
	if req.KeywordFilter != nil {
		existing.KeywordFilter = strings.TrimSpace(*req.KeywordFilter)
	}
	if strings.TrimSpace(req.BodyMode) != "" {
		bm, err := webhook.ValidateBodyMode(req.BodyMode)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		existing.BodyMode = bm
	}
	if req.IncludeWorkAccounts != nil {
		existing.IncludeWorkAccounts = *req.IncludeWorkAccounts
	}
	if strings.TrimSpace(req.WorkBodyMode) != "" {
		wm, err := webhook.ValidateWorkBodyMode(req.WorkBodyMode)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		existing.WorkBodyMode = wm
	}

	revealedSecret, status, err := s.configureWebhookTarget(existing, req)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}

	if err := db.UpdateWebhookSubscription(ctx, s.store.DB(), existing); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update webhook subscription")
		return
	}

	resp := map[string]any{"webhook": toWebhookSubscriptionDTO(existing)}
	if revealedSecret != "" {
		resp["secret"] = revealedSecret
	}
	writeJSON(w, http.StatusOK, resp)
}

// configureWebhookTarget keeps the endpoint and its credential in the same
// subscription write. Only newly configured generic secrets may be revealed.
func (s *Server) configureWebhookTarget(sub *db.WebhookSubscription, req webhookSubscriptionUpsertRequest) (string, int, error) {
	previousType := sub.TargetType
	targetType := previousType
	if req.TargetType != nil {
		targetType = strings.TrimSpace(*req.TargetType)
	}
	if targetType == "" {
		targetType = db.WebhookTargetTypeGeneric
	}
	sub.TargetType = targetType
	plainSecret := req.Secret

	switch targetType {
	case db.WebhookTargetTypeSCMax:
		if req.RotateSecret {
			return "", http.StatusBadRequest, errors.New("SCMax SendKey must be replaced manually; rotate_secret is unsupported")
		}
		if req.SCMaxTags != nil {
			tags, _ := json.Marshal(webhook.CleanSCMaxTags(req.SCMaxTags))
			sub.SCMaxTagsJSON = string(tags)
		}
		if plainSecret == "" && previousType == db.WebhookTargetTypeSCMax {
			return "", 0, nil
		}
		endpoint, err := webhook.SCMaxEndpoint(plainSecret)
		if err != nil {
			return "", http.StatusBadRequest, err
		}
		sub.URL = endpoint

	case db.WebhookTargetTypeGeneric:
		replacingSCMax := previousType == db.WebhookTargetTypeSCMax
		targetURL := strings.TrimSpace(req.URL)
		if targetURL != "" || previousType == "" || replacingSCMax {
			if err := s.validateWebhookURL(targetURL); err != nil {
				return "", http.StatusBadRequest, err
			}
			sub.URL = targetURL
		}
		sub.SCMaxTagsJSON = "[]"
		plainSecret = strings.TrimSpace(plainSecret)
		if replacingSCMax {
			if _, err := webhook.SCMaxEndpoint(plainSecret); err == nil {
				return "", http.StatusBadRequest, errors.New("switching to a standard Webhook requires a new HMAC secret or an empty secret to generate one")
			}
		}
		if plainSecret == "" {
			if previousType == db.WebhookTargetTypeGeneric && !req.RotateSecret {
				return "", 0, nil
			}
			var err error
			plainSecret, err = webhook.GenerateSecret()
			if err != nil {
				return "", http.StatusInternalServerError, errors.New("failed to generate webhook secret")
			}
		}

	default:
		return "", http.StatusBadRequest, errors.New("target_type must be generic or scmax")
	}

	if s.cipher == nil {
		return "", http.StatusInternalServerError, errors.New("encryption cipher is not configured")
	}
	encrypted, err := s.cipher.EncryptString(plainSecret)
	if err != nil {
		return "", http.StatusInternalServerError, errors.New("failed to encrypt webhook secret")
	}
	sub.EncryptedSecret = encrypted
	if targetType == db.WebhookTargetTypeSCMax {
		return "", 0, nil
	}
	return plainSecret, 0, nil
}

func (s *Server) handleDeleteWebhook(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := db.DeleteWebhookSubscription(r.Context(), s.store.DB(), id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "webhook subscription not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to delete webhook subscription")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

func (s *Server) handleTestWebhook(w http.ResponseWriter, r *http.Request) {
	if s.webhookWorker == nil {
		writeError(w, http.StatusServiceUnavailable, "webhook delivery worker is not configured")
		return
	}
	id := r.PathValue("id")
	del, err := s.webhookWorker.SendTestEvent(r.Context(), id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "webhook subscription not found")
			return
		}
		if errors.Is(err, webhook.ErrInvalidURL) || errors.Is(err, webhook.ErrBlockedURL) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to send test webhook: "+err.Error())
		return
	}
	sub, _ := db.GetWebhookSubscriptionByID(r.Context(), s.store.DB(), del.SubscriptionID)
	subName := ""
	if sub != nil {
		subName = sub.Name
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"delivery": toWebhookDeliveryDTO(del, subName, ""),
	})
}

func (s *Server) handleListWebhookDeliveries(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	limit := 50
	if v, err := strconv.Atoi(strings.TrimSpace(q.Get("limit"))); err == nil && v > 0 {
		limit = v
	}
	if limit > 200 {
		limit = 200
	}
	offset := 0
	if v, err := strconv.Atoi(strings.TrimSpace(q.Get("offset"))); err == nil && v >= 0 {
		offset = v
	}

	filter := db.WebhookDeliveryFilter{
		SubscriptionID: strings.TrimSpace(q.Get("subscription_id")),
		Status:         strings.TrimSpace(q.Get("status")),
		EventType:      strings.TrimSpace(q.Get("event_type")),
		Limit:          limit,
		Offset:         offset,
	}

	total, err := db.CountWebhookDeliveries(ctx, s.store.DB(), filter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to count webhook deliveries")
		return
	}
	deliveries, err := db.QueryWebhookDeliveries(ctx, s.store.DB(), filter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list webhook deliveries")
		return
	}

	subs, _ := db.ListWebhookSubscriptions(ctx, s.store.DB())
	subNames := make(map[string]string, len(subs))
	for _, sub := range subs {
		subNames[sub.ID] = sub.Name
	}
	accounts, _ := db.ListAccounts(ctx, s.store.DB())
	accNames := make(map[string]string, len(accounts))
	for _, acc := range accounts {
		accNames[acc.ID] = acc.Name
	}

	out := make([]webhookDeliveryDTO, 0, len(deliveries))
	for _, d := range deliveries {
		out = append(out, toWebhookDeliveryDTO(d, subNames[d.SubscriptionID], accNames[d.AccountID]))
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"deliveries": out,
		"total":      total,
		"limit":      limit,
		"offset":     offset,
	})
}

func (s *Server) handleReplayWebhookDelivery(w http.ResponseWriter, r *http.Request) {
	if s.webhookWorker == nil {
		writeError(w, http.StatusServiceUnavailable, "webhook delivery worker is not configured")
		return
	}
	id := r.PathValue("id")
	del, err := s.webhookWorker.ReplayDelivery(r.Context(), id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "webhook delivery not found")
			return
		}
		if errors.Is(err, db.ErrDeliveryInProgress) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to replay webhook delivery: "+err.Error())
		return
	}

	subName := ""
	if sub, serr := db.GetWebhookSubscriptionByID(r.Context(), s.store.DB(), del.SubscriptionID); serr == nil && sub != nil {
		subName = sub.Name
	}
	accName := ""
	if del.AccountID != "" {
		if acc, aerr := db.GetAccountByID(r.Context(), s.store.DB(), del.AccountID); aerr == nil && acc != nil {
			accName = acc.Name
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"delivery": toWebhookDeliveryDTO(del, subName, accName),
	})
}

type webhookHistoryReplayRequest struct {
	Cursor    string `json:"cursor"`
	Days      int    `json:"days"`
	EventType string `json:"event_type"`
	Limit     int    `json:"limit"`
}

// handleReplayWebhookHistory enqueues replay=true Envelope v2 webhook deliveries for historical
// messages matching subscription {id} within a bounded time window, deduplicated by deterministic event_id.
func (s *Server) handleReplayWebhookHistory(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	subID := strings.TrimSpace(r.PathValue("id"))
	sub, err := db.GetWebhookSubscriptionByID(ctx, s.store.DB(), subID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "webhook subscription not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to load webhook subscription")
		return
	}
	if !sub.Enabled {
		writeError(w, http.StatusConflict, "webhook subscription is disabled")
		return
	}

	var req webhookHistoryReplayRequest
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json body")
			return
		}
	}

	days := req.Days
	if days <= 0 {
		days = 30
	}
	if days > 365 {
		days = 365
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 200 {
		limit = 200
	}
	eventType := strings.TrimSpace(req.EventType)
	if eventType == "" {
		eventType = archive.EventMailReceived
	}
	if eventType != archive.EventMailReceived && eventType != archive.EventMailCollected && eventType != archive.EventMailArchived {
		writeError(w, http.StatusBadRequest, "event_type must be mail.received, mail.collected, or mail.archived")
		return
	}
	if !archive.SubscriptionMatchesEvent(sub, eventType) {
		writeError(w, http.StatusBadRequest, "subscription does not subscribe to event_type "+eventType)
		return
	}

	since := s.now().UTC().AddDate(0, 0, -days)
	var beforeTime, beforeID string
	if req.Cursor != "" {
		beforeTime, beforeID, _ = strings.Cut(req.Cursor, "|")
		if _, err := time.Parse(db.TimeFormat, beforeTime); err != nil || beforeID == "" {
			writeError(w, http.StatusBadRequest, "invalid replay cursor")
			return
		}
	}
	accounts, err := db.ListAccounts(ctx, s.store.DB())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load accounts")
		return
	}
	accMap := make(map[string]*db.Account, len(accounts))
	var ids []string
	for _, a := range accounts {
		if ok, _ := archive.SubscriptionMatchesAccount(sub, a); ok {
			accMap[a.ID] = a
			ids = append(ids, a.ID)
		}
	}
	const scanLimit = 2000
	msgs, err := db.ListRecentMessagesForWebhookReplay(ctx, s.store.DB(), eventType, since, ids, beforeTime, beforeID, scanLimit+1)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to scan historical messages")
		return
	}

	now := s.now().UTC()
	matched := 0
	enqueued := 0
	dedupSkipped := 0
	scanned := 0
	nextCursor := ""
	err = func() error {
		for _, candidate := range msgs {
			if enqueued >= limit || scanned >= scanLimit {
				last := msgs[scanned-1]
				nextCursor = last.EventTime + "|" + last.ID
				break
			}
			scanned++
			acc := accMap[candidate.AccountID]
			if !archive.SubscriptionMatchesKeywordFields(sub, candidate.Subject, candidate.FromText, candidate.ToText) {
				continue
			}
			m, err := db.GetMessageByID(ctx, s.store.DB(), candidate.ID)
			if err != nil {
				return err
			}
			if m.IsSent || m.AccountID != acc.ID {
				continue
			}
			switch eventType {
			case archive.EventMailReceived:
				if m.ReceivedAt.Before(since) {
					continue
				}
			case archive.EventMailArchived:
				if m.State != db.StateRemoteRemoved || m.RemoteRemovedAt == nil || m.RemoteRemovedAt.Before(since) {
					continue
				}
			}
			memberships, ferr := db.ListFolderMembershipsForMessage(ctx, s.store.DB(), m.ID)
			if ferr != nil {
				return ferr
			}
			folderPaths := make([]string, 0, len(memberships))
			recentCollectionPaths := make([]string, 0, len(memberships))
			for _, mem := range memberships {
				folderPaths = append(folderPaths, mem.FolderPath)
				if mem.Kind == db.FolderKindCollection && !mem.CopiedAt.Before(since) {
					recentCollectionPaths = append(recentCollectionPaths, mem.FolderPath)
				}
			}

			if eventType == archive.EventMailCollected {
				// Must actually have been copied into at least one matching collection folder within the window.
				if len(recentCollectionPaths) == 0 || !archive.SubscriptionMatchesFolders(sub, recentCollectionPaths) {
					continue
				}
			} else if !archive.SubscriptionMatchesFolders(sub, folderPaths) {
				continue
			}

			matched++
			atts, aerr := db.ListAttachmentsByMessage(ctx, s.store.DB(), m.ID)
			if aerr != nil {
				return aerr
			}
			_, explicit := archive.SubscriptionMatchesAccount(sub, acc)
			if mode, allowed := archive.EffectiveWebhookBodyMode(sub, acc, explicit); allowed && mode != db.WebhookBodyModeMetadataOnly {
				if err := archive.BackfillWebhookDigests(ctx, s.store.DB(), s.storage, m, atts); err != nil {
					return err
				}
			}
			var added bool
			err = s.store.WithTx(ctx, func(tx *sql.Tx) error {
				var err error
				added, err = s.archive.EnqueueReplayWebhookEventTx(ctx, tx, sub, eventType, acc, m, folderPaths, atts, now)
				return err
			})
			if err != nil {
				return err
			}
			if added {
				enqueued++
			} else {
				dedupSkipped++
			}
		}
		return nil
	}()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to enqueue replay deliveries")
		return
	}
	if enqueued > 0 && s.webhookWorker != nil {
		s.webhookWorker.Trigger()
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"subscription_id": sub.ID,
		"event_type":      eventType,
		"days":            days,
		"total_scanned":   scanned,
		"truncated":       nextCursor != "",
		"next_cursor":     nextCursor,
		"matched_count":   matched,
		"enqueued_count":  enqueued,
		"dedup_skipped":   dedupSkipped,
	})
}
