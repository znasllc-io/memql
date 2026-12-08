package telephony

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
)

type telnyxNumber struct {
	ID                 string `json:"id"`
	PhoneNumber        string `json:"phone_number"`
	PhoneNumberType    string `json:"phone_number_type"`
	Country            string `json:"country_iso_alpha2"`
	CountryCode        string `json:"country_code"`
	Status             string `json:"status"`
	RequirementsStatus string `json:"requirements_status"`
	Cost               struct {
		Monthly  string `json:"monthly_cost"`
		Upfront  string `json:"upfront_cost"`
		Currency string `json:"currency"`
	} `json:"cost_information"`
	Features []struct {
		Name string `json:"name"`
	} `json:"features"`
	Regions []struct {
		Type string `json:"region_type"`
		Name string `json:"region_name"`
	} `json:"region_information"`
}

func telnyxNumberValue(raw telnyxNumber) (Number, error) {
	monthly, err := ParseDecimalMicros(raw.Cost.Monthly)
	if raw.Cost.Monthly != "" && err != nil {
		return Number{}, err
	}
	upfront, err := ParseDecimalMicros(raw.Cost.Upfront)
	if raw.Cost.Upfront != "" && err != nil {
		return Number{}, err
	}
	country := raw.Country
	if country == "" {
		country = raw.CountryCode
	}
	region := ""
	if len(raw.Regions) > 0 {
		region = raw.Regions[len(raw.Regions)-1].Name
	}
	capabilities := make([]string, 0, len(raw.Features))
	for _, feature := range raw.Features {
		capabilities = append(capabilities, feature.Name)
	}
	return Number{ProviderID: raw.ID, E164: raw.PhoneNumber, Type: raw.PhoneNumberType, CountryCode: country, Region: region, Status: raw.Status, RequirementsStatus: raw.RequirementsStatus, MonthlyCostMicros: monthly, UpfrontCostMicros: upfront, Capabilities: capabilities}, nil
}

func (p *TelnyxProvider) SearchNumbers(ctx context.Context, q NumberQuery) ([]Number, error) {
	country := q.CountryCode
	if country == "" {
		country = "US"
	}
	if !ValidCountryCode(country) || !ValidNumberType(q.Type) {
		return nil, ErrInvalid
	}
	values := url.Values{}
	values.Set("filter[country_code]", country)
	values.Set("filter[features][]", "voice")
	kind := q.Type
	if kind == "" {
		kind = "local"
	}
	values.Set("filter[phone_number_type]", kind)
	if q.AreaCode != "" {
		values.Set("filter[national_destination_code]", q.AreaCode)
	}
	if q.Contains != "" {
		values.Set("filter[phone_number][contains]", q.Contains)
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 50 {
		return nil, fmt.Errorf("%w: number search is limited to 50 results", ErrInvalid)
	}
	values.Set("filter[limit]", strconv.Itoa(limit))
	var response struct {
		Data []telnyxNumber `json:"data"`
	}
	if err := p.do(ctx, "number search", http.MethodGet, "/available_phone_numbers?"+values.Encode(), "", nil, &response, false); err != nil {
		return nil, err
	}
	out := []Number{}
	for _, raw := range response.Data {
		if !ValidE164(raw.PhoneNumber) {
			continue
		}
		n, err := telnyxNumberValue(raw)
		if err != nil {
			return nil, fmt.Errorf("%w: provider cost was invalid", ErrUnavailable)
		}
		// Search results are ordered by E.164, which is also their purchase identifier.
		n.ProviderID = n.E164
		out = append(out, n)
	}
	return out, nil
}

type telnyxNumberOrder struct {
	ID                string         `json:"id"`
	Status            string         `json:"status"`
	CustomerReference string         `json:"customer_reference"`
	PhoneNumbers      []telnyxNumber `json:"phone_numbers"`
}

func telnyxOrderValue(raw telnyxNumberOrder) (NumberOrder, error) {
	order := NumberOrder{ID: raw.ID, Status: raw.Status, CustomerReference: raw.CustomerReference}
	if len(raw.PhoneNumbers) > 0 {
		n, err := telnyxNumberValue(raw.PhoneNumbers[0])
		if err != nil {
			return NumberOrder{}, err
		}
		n.OrderID = raw.ID
		order.Number = n
		order.RequirementsStatus = n.RequirementsStatus
	}
	return order, nil
}

func (p *TelnyxProvider) OrderNumber(ctx context.Context, n Number, operation string) (NumberOrder, error) {
	if !ValidE164(n.E164) || !ValidOperationID(operation) {
		return NumberOrder{}, ErrInvalid
	}
	input := map[string]any{
		"phone_numbers":      []map[string]string{{"phone_number": n.E164}},
		"customer_reference": operation,
	}
	if p.connectionID != "" {
		input["connection_id"] = p.connectionID
	}
	if p.messagingProfileID != "" {
		input["messaging_profile_id"] = p.messagingProfileID
	}
	var response struct {
		Data telnyxNumberOrder `json:"data"`
	}
	if err := p.do(ctx, "number order", http.MethodPost, "/number_orders", "", input, &response, true); err != nil {
		return NumberOrder{}, err
	}
	order, err := telnyxOrderValue(response.Data)
	if err != nil || order.ID == "" {
		return NumberOrder{}, Uncertain(errors.New("number order response omitted its id"))
	}
	return order, nil
}

func (p *TelnyxProvider) NumberOrder(ctx context.Context, id string) (NumberOrder, error) {
	var response struct {
		Data telnyxNumberOrder `json:"data"`
	}
	err := p.do(ctx, "number order read", http.MethodGet, "/number_orders/"+url.PathEscape(id), "", nil, &response, false)
	if isProviderNotFound(err) {
		return NumberOrder{}, ErrNotFound
	}
	if err != nil {
		return NumberOrder{}, err
	}
	return telnyxOrderValue(response.Data)
}

func (p *TelnyxProvider) NumberOrderByReference(ctx context.Context, reference string) (NumberOrder, error) {
	if !ValidOperationID(reference) {
		return NumberOrder{}, ErrInvalid
	}
	var response struct {
		Data []telnyxNumberOrder `json:"data"`
	}
	path := "/number_orders?filter[customer_reference]=" + url.QueryEscape(reference)
	if err := p.do(ctx, "number order reconciliation", http.MethodGet, path, "", nil, &response, false); err != nil {
		return NumberOrder{}, err
	}
	if len(response.Data) == 0 {
		return NumberOrder{}, ErrNotFound
	}
	if len(response.Data) != 1 {
		return NumberOrder{}, fmt.Errorf("%w: customer reference matched %d orders", ErrConflict, len(response.Data))
	}
	return telnyxOrderValue(response.Data[0])
}

func (p *TelnyxProvider) ConfigureNumber(ctx context.Context, n Number) (Number, error) {
	if n.ProviderID == "" {
		return Number{}, ErrInvalid
	}
	input := map[string]string{}
	if p.connectionID != "" {
		input["connection_id"] = p.connectionID
	}
	if p.messagingProfileID != "" {
		input["messaging_profile_id"] = p.messagingProfileID
	}
	if len(input) == 0 {
		return Number{}, fmt.Errorf("%w: no Telnyx connection or messaging profile is configured", ErrUnavailable)
	}
	var response struct {
		Data telnyxNumber `json:"data"`
	}
	if err := p.do(ctx, "number configuration", http.MethodPatch, "/phone_numbers/"+url.PathEscape(n.ProviderID), "", input, &response, true); err != nil {
		return Number{}, err
	}
	configured, err := telnyxNumberValue(response.Data)
	if err == nil && configured.ProviderID != "" {
		n = configured
	}
	if backend, ok := p.calls.(interface {
		ConfigureNumber(context.Context, Number) error
	}); ok {
		if err := backend.ConfigureNumber(ctx, n); err != nil {
			return Number{}, Uncertain(err)
		}
	}
	n.Status = "active"
	return n, nil
}

func (p *TelnyxProvider) NumberByAddress(ctx context.Context, address string) (Number, error) {
	if !ValidE164(address) {
		return Number{}, ErrInvalid
	}
	var response struct {
		Data []telnyxNumber `json:"data"`
	}
	if err := p.do(ctx, "number lookup", http.MethodGet, "/phone_numbers?filter[phone_number]="+url.QueryEscape(address), "", nil, &response, false); err != nil {
		return Number{}, err
	}
	if len(response.Data) == 0 {
		return Number{}, ErrNotFound
	}
	if len(response.Data) != 1 {
		return Number{}, fmt.Errorf("%w: phone number lookup was not unique", ErrConflict)
	}
	return telnyxNumberValue(response.Data[0])
}

func (p *TelnyxProvider) ReleaseNumber(ctx context.Context, n Number) error {
	if n.ProviderID == "" {
		return ErrInvalid
	}
	err := p.do(ctx, "number release", http.MethodDelete, "/phone_numbers/"+url.PathEscape(n.ProviderID), "", nil, nil, true)
	if isProviderNotFound(err) {
		err = nil
	}
	if err != nil {
		return err
	}
	if backend, ok := p.calls.(interface {
		ReleaseNumber(context.Context, Number) error
	}); ok {
		if err := backend.ReleaseNumber(ctx, n); err != nil {
			return Uncertain(err)
		}
	}
	return nil
}

func isProviderNotFound(err error) bool {
	var providerErr *ProviderError
	return errors.As(err, &providerErr) && providerErr.Status == http.StatusNotFound
}
