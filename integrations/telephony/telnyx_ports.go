package telephony

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
)

type telnyxPortOrder struct {
	ID                string `json:"id"`
	CustomerReference string `json:"customer_reference"`
	Status            struct {
		Value   string `json:"value"`
		Details []struct {
			Description string `json:"description"`
		} `json:"details"`
	} `json:"status"`
	RequirementsMet bool `json:"requirements_met"`
	Messaging       struct {
		Capable   bool   `json:"messaging_capable"`
		Status    string `json:"messaging_port_status"`
		Completed bool   `json:"messaging_port_completed"`
	} `json:"messaging"`
	PhoneNumbers []struct {
		PhoneNumber string `json:"phone_number"`
	} `json:"phone_numbers"`
	UpdatedAt string `json:"updated_at"`
}

func telnyxPortValue(raw telnyxPortOrder) PortOrder {
	order := PortOrder{ProviderID: raw.ID, CustomerReference: raw.CustomerReference, Status: raw.Status.Value, RequirementsMet: raw.RequirementsMet, MessagingStatus: raw.Messaging.Status, UpdatedAt: telnyxTime(raw.UpdatedAt)}
	if len(raw.PhoneNumbers) > 0 {
		order.E164 = raw.PhoneNumbers[0].PhoneNumber
	}
	parts := []string{}
	for _, detail := range raw.Status.Details {
		if text := strings.TrimSpace(detail.Description); text != "" {
			parts = append(parts, text)
		}
	}
	order.Detail = strings.Join(parts, "; ")
	if len(order.Detail) > 2000 {
		order.Detail = order.Detail[:2000]
	}
	return order
}

func portAdmin(details PortDetails) map[string]string {
	return nonEmptyMap(map[string]string{
		"entity_name":          details.AccountHolder,
		"auth_person_name":     details.AuthorizedPerson,
		"account_number":       details.AccountNumber,
		"pin_passcode":         details.PIN,
		"billing_phone_number": details.BillingPhoneNumber,
	})
}
func portLocation(details PortDetails) map[string]string {
	return nonEmptyMap(map[string]string{
		"street_address":      details.StreetAddress,
		"extended_address":    details.ExtendedAddress,
		"locality":            details.Locality,
		"administrative_area": details.AdministrativeArea,
		"postal_code":         details.PostalCode,
		"country_code":        details.CountryCode,
	})
}
func nonEmptyMap(values map[string]string) map[string]string {
	out := map[string]string{}
	for key, value := range values {
		if strings.TrimSpace(value) != "" {
			out[key] = strings.TrimSpace(value)
		}
	}
	return out
}

func (p *TelnyxProvider) CheckPortability(ctx context.Context, e164 string) (Portability, error) {
	if !ValidE164(e164) {
		return Portability{}, ErrInvalid
	}
	var response struct {
		Data []struct {
			PhoneNumber       string `json:"phone_number"`
			Portable          bool   `json:"portable"`
			FastPortable      bool   `json:"fast_portable"`
			NotPortableReason string `json:"not_portable_reason"`
		} `json:"data"`
	}
	if err := p.do(ctx, "portability check", http.MethodPost, "/portability_checks", "", map[string]any{"phone_numbers": []string{e164}}, &response, false); err != nil {
		return Portability{}, err
	}
	for _, result := range response.Data {
		if result.PhoneNumber == e164 {
			return Portability{E164: e164, Portable: result.Portable, FastPortable: result.FastPortable, Reason: result.NotPortableReason}, nil
		}
	}
	return Portability{}, errors.New("telephony: portability response omitted the requested number")
}

func (p *TelnyxProvider) CreatePortOrder(ctx context.Context, in PortInput) (PortOrder, error) {
	if !ValidE164(in.E164) || !ValidOperationID(in.IdempotencyKey) {
		return PortOrder{}, ErrInvalid
	}
	reference := strings.TrimSpace(in.CustomerRef)
	if reference == "" {
		reference = in.IdempotencyKey
	}
	input := map[string]any{"phone_numbers": []string{in.E164}, "customer_reference": reference}
	var response struct {
		Data []telnyxPortOrder `json:"data"`
	}
	if err := p.do(ctx, "port order create", http.MethodPost, "/porting_orders", "", input, &response, true); err != nil {
		return PortOrder{}, err
	}
	if len(response.Data) != 1 {
		return PortOrder{}, Uncertain(errors.New("port order was split or omitted its id; reconcile by customer reference before continuing"))
	}
	return telnyxPortValue(response.Data[0]), nil
}

func (p *TelnyxProvider) UpdatePortOrder(ctx context.Context, id string, details PortDetails) (PortOrder, error) {
	input := map[string]any{
		"end_user": map[string]any{"admin": portAdmin(details), "location": portLocation(details)},
	}
	configuration := map[string]string{}
	if p.connectionID != "" {
		configuration["connection_id"] = p.connectionID
	}
	if p.messagingProfileID != "" {
		configuration["messaging_profile_id"] = p.messagingProfileID
	}
	if len(configuration) > 0 {
		input["phone_number_configuration"] = configuration
	}
	documents := map[string]string{}
	if details.LOADocumentID != "" {
		documents["loa"] = details.LOADocumentID
	}
	if details.InvoiceDocumentID != "" {
		documents["invoice"] = details.InvoiceDocumentID
	}
	if len(documents) > 0 {
		input["documents"] = documents
	}
	var response struct {
		Data telnyxPortOrder `json:"data"`
	}
	if err := p.do(ctx, "port order update", http.MethodPatch, "/porting_orders/"+url.PathEscape(id), "", input, &response, true); err != nil {
		return PortOrder{}, err
	}
	return telnyxPortValue(response.Data), nil
}

func (p *TelnyxProvider) SubmitPortOrder(ctx context.Context, id string) (PortOrder, error) {
	var response struct {
		Data telnyxPortOrder `json:"data"`
	}
	if err := p.do(ctx, "port order submit", http.MethodPost, "/porting_orders/"+url.PathEscape(id)+"/actions/confirm", "", map[string]any{}, &response, true); err != nil {
		return PortOrder{}, err
	}
	return telnyxPortValue(response.Data), nil
}

func (p *TelnyxProvider) PortOrder(ctx context.Context, id string) (PortOrder, error) {
	var response struct {
		Data telnyxPortOrder `json:"data"`
	}
	err := p.do(ctx, "port order read", http.MethodGet, "/porting_orders/"+url.PathEscape(id), "", nil, &response, false)
	if isProviderNotFound(err) {
		return PortOrder{}, ErrNotFound
	}
	if err != nil {
		return PortOrder{}, err
	}
	return telnyxPortValue(response.Data), nil
}

func (p *TelnyxProvider) PortOrderByReference(ctx context.Context, reference string) (PortOrder, error) {
	if !ValidOperationID(reference) {
		return PortOrder{}, ErrInvalid
	}
	var response struct {
		Data []telnyxPortOrder `json:"data"`
	}
	if err := p.do(ctx, "port order reconciliation", http.MethodGet, "/porting_orders?filter[customer_reference]="+url.QueryEscape(reference), "", nil, &response, false); err != nil {
		return PortOrder{}, err
	}
	if len(response.Data) == 0 {
		return PortOrder{}, ErrNotFound
	}
	if len(response.Data) != 1 {
		return PortOrder{}, errors.New("telephony: customer reference matched multiple port orders")
	}
	return telnyxPortValue(response.Data[0]), nil
}
