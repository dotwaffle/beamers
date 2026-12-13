package acceptance_test

import (
	"maps"
	"net/http"
	"strings"
	"testing"
)

func TestEventCreationRejectsInvalidTimezoneAndLocale(t *testing.T) {
	client, server := startAuthenticatedAdministrator(t)
	valid := map[string]string{
		"name":               "Revision 2026",
		"planned_start_date": "2026-08-21",
		"planned_end_date":   "2026-08-23",
		"timezone":           "Europe/Berlin",
		"event_locale":       "de-DE",
		"event_day_boundary": "06:00",
		"command_id":         "create-event-invalid",
	}
	tests := []struct {
		name     string
		field    string
		value    string
		wantBody string
	}{
		{
			name: "timezone", field: "timezone", value: "Mars/Olympus_Mons",
			wantBody: `{"field":"timezone","message":"must be a recognized IANA timezone such as Europe/Berlin"}` + "\n",
		},
		{
			name: "Event Locale", field: "event_locale", value: "not_a_locale",
			wantBody: `{"field":"event_locale","message":"must be a recognized BCP 47 language tag such as en-GB"}` + "\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			input := make(map[string]string, len(valid))
			maps.Copy(input, valid)
			input[test.field] = test.value
			input["command_id"] = "create-event-invalid-" + strings.ReplaceAll(strings.ToLower(test.name), " ", "-")
			assertJSONRequest(
				t, client, server.address, "/admin/events", input,
				http.StatusUnprocessableEntity, test.wantBody,
			)
		})
	}
	server.stop(t)
}

func TestAdministratorCreatesIndividualAccount(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	created := assertJSONRequest(
		t,
		administrator,
		server.address,
		"/admin/accounts",
		map[string]string{
			"name":       "Pat Producer",
			"password":   "producer correct horse battery staple",
			"command_id": "create-account-pat",
		},
		http.StatusCreated,
		"{\"id\":2,\"name\":\"Pat Producer\",\"administrator\":false}\n",
	)
	_ = created

	producer := authenticatedClient(t)
	assertJSONRequest(
		t,
		producer,
		server.address,
		"/auth/sign-in",
		map[string]string{
			"name":     "Pat Producer",
			"password": "producer correct horse battery staple",
		},
		http.StatusNoContent,
		"",
	)
	response := get(t, producer, server.address, "/auth/session")
	if err := response.Body.Close(); err != nil {
		t.Errorf("close created Account session response: %v", err)
	}
	if response.StatusCode != http.StatusOK {
		t.Errorf("created Account sign-in status = %d, want %d", response.StatusCode, http.StatusOK)
	}
	server.stop(t)
}

func TestAdministratorGrantsOperatorAccess(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	assertJSONRequest(
		t, administrator, server.address, "/admin/events",
		validEventInput(), http.StatusCreated,
		"{\"id\":1,\"name\":\"Revision 2026\",\"planned_start_date\":\"2026-08-21\",\"planned_end_date\":\"2026-08-23\",\"timezone\":\"Europe/Berlin\",\"event_locale\":\"de-DE\",\"content_language\":\"en-GB\",\"event_day_boundary\":\"06:00\",\"revision\":1}\n",
	)
	assertJSONRequest(
		t, administrator, server.address, "/admin/accounts",
		map[string]string{
			"name": "Opal Operator", "password": "operator correct horse battery staple",
			"command_id": "create-account-opal",
		},
		http.StatusCreated, "{\"id\":2,\"name\":\"Opal Operator\",\"administrator\":false}\n",
	)
	assertJSONRequest(
		t, administrator, server.address, "/admin/events/1/grants",
		map[string]any{
			"account_id": 2, "role": "Operator", "command_id": "grant-opal-operator",
			"display_group_keys": []string{"crew:stage"},
			"capabilities":       []string{"EmergencyAlert", "ViewResults"},
		},
		http.StatusCreated,
		"{\"event_id\":1,\"account_id\":2,\"role\":\"Operator\",\"display_group_keys\":[\"crew:stage\"],\"capabilities\":[\"EmergencyAlert\",\"ViewResults\"]}\n",
	)
	server.stop(t)
}

func TestUnscopedOperatorCannotStartSession(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	sessionID := prepareActiveSchedule(t, administrator, server)
	operator := provisionOperatorWithLanes(t, administrator, server, nil)
	// An Operator of the Event passes the Operations page gate. The page
	// offers no Start form for a Session outside the Lane scope, so the
	// test posts the form of the administrator's row with the Operator's
	// CSRF token. The Session service refuses it and records the refusal;
	// the gate would record nothing.
	page := getFrontendPage(t, operator, server.address, sessionOperationsPath)
	if page.status != http.StatusOK || strings.Contains(page.body, operationAction("start-session")) {
		t.Fatalf("unscoped Operator Operations page = %d, or it offers a Start form", page.status)
	}
	values := sessionOperationForm(t, administrator, server.address, sessionID, operationAction("start-session"))
	values.Set("csrf_token", requireFrontendCSRF(t, page))
	values.Set("command_id", "unscoped-operator-start")
	refused := postSessionOperation(t, operator, server.address, sessionOperationsPath, values)
	if refused.status != http.StatusForbidden {
		t.Errorf("unscoped Operator Start = %d %q, want 403", refused.status, refused.body)
	}
	if audits := sessionAudits(t, administrator, server.address, "StartSession", sessionID); !maps.Equal(audits,
		map[string]int{"Rejected:session_scope_required": 1}) {
		t.Errorf("unscoped Operator Start Audit Entries = %v, want one session_scope_required refusal", audits)
	}
	if revision := sessionLiveRevision(t, administrator, server.address, sessionID); revision != 0 {
		t.Errorf("refused Start moved the Session to revision %d", revision)
	}
	server.stop(t)
}
