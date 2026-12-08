package model

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/resident-labs/dyna/contract"
)

type CredentialState string

const (
	CredentialConnected    CredentialState = "connected"
	CredentialSignInNeeded CredentialState = "sign_in_needed"
	CredentialExpired      CredentialState = "sign_in_expired"
	CredentialFailed       CredentialState = "failed"
	CredentialUnknown      CredentialState = "unknown"
)

type Credential struct {
	ID       string          `json:"id"`
	Index    string          `json:"auth_index"`
	Provider string          `json:"provider"`
	State    CredentialState `json:"state"`
	// DisplayName and BaseURL describe a provider the owner added.
	DisplayName string   `json:"display_name"`
	BaseURL     string   `json:"base_url"`
	Models      []string `json:"models"`
	// SignInBy is when a sign_in_needed credential's access token ends.
	SignInBy     *time.Time    `json:"sign_in_by"`
	RenewalError *RenewalError `json:"renewal_error"`
	LimitedUntil *time.Time    `json:"limited_until"`
	PauseReason  string        `json:"pause_reason"`
}

// RenewalError is a credential's last failed renewal as the proxy classified it.
type RenewalError struct {
	Code       string     `json:"code"`
	HTTPStatus int        `json:"http_status"`
	At         *time.Time `json:"at"`
}

// Contract is the renewal error as accounts and their notices carry it; none without one.
func (e *RenewalError) Contract() *contract.AccountRenewalError {
	if e == nil {
		return nil
	}
	return &contract.AccountRenewalError{Code: e.Code, HTTPStatus: e.HTTPStatus, At: e.At}
}

func (m managementClient) credentials(ctx context.Context) ([]Credential, error) {
	data, err := m.request(ctx, http.MethodGet, "/dyna/credentials", nil)
	if err != nil {
		return nil, err
	}
	var response struct {
		Credentials []Credential `json:"credentials"`
	}
	if json.Unmarshal(data, &response) != nil {
		return nil, errors.New("management response invalid")
	}
	for _, credential := range response.Credentials {
		switch credential.State {
		case CredentialConnected, CredentialSignInNeeded, CredentialExpired, CredentialFailed, CredentialUnknown:
		default:
			return nil, errors.New("management response invalid")
		}
	}
	return response.Credentials, nil
}

func (c *Connections) Credentials(ctx context.Context) ([]Credential, error) {
	return c.management.credentials(ctx)
}

func (c *Connections) ResumeCredential(ctx context.Context, id string) error {
	body, _ := json.Marshal(struct {
		ID string `json:"id"`
	}{id})
	_, err := c.management.request(ctx, http.MethodPost, "/dyna/credentials/resume", body)
	return err
}

func (c *Connections) RemoveCredential(ctx context.Context, id string) error {
	body, _ := json.Marshal(struct {
		ID string `json:"id"`
	}{id})
	_, err := c.management.request(ctx, http.MethodPost, "/dyna/credentials/remove", body)
	return err
}
