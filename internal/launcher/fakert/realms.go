package main

// realms.go — the realms a fake Keycloak container holds, and its admin API:
// what a start needs of it to create a realm and keep its accounts, and a
// clean to delete one.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// realmFile: where FAKERT_DIR keeps the realm a Keycloak container holds,
// one file per realm, which outlives the container as a realm outlives
// Keycloak in its database. A request names the realm, so a name that leads
// out of FAKERT_DIR is refused.
func realmFile(container, realm string) (string, error) {
	name := "realm-" + container + "-" + realm + ".json"
	if !filepath.IsLocal(name) {
		return "", fmt.Errorf("%q names no realm", realm)
	}
	return filepath.Join(os.Getenv("FAKERT_DIR"), name), nil
}

// realmHeld: whether a Keycloak container holds realm, as its admin API
// created it.
func realmHeld(container, realm string) bool {
	_, err := heldRealm(container, realm)
	return err == nil
}

// heldRealm: the realm document a Keycloak container holds.
func heldRealm(container, realm string) (map[string]any, error) {
	file, err := realmFile(container, realm)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("%s holds no realm %s: %w", container, realm, err)
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("the realm %s, at %s: %v", realm, container, err)
	}
	return doc, nil
}

// keepRealm writes doc as the realm a Keycloak container holds. Each client
// and each of its mappers gets the id the admin API addresses it by, as
// Keycloak gives them one.
func keepRealm(container, realm string, doc map[string]any) error {
	for _, client := range members(doc, "clients") {
		if client["id"] == nil {
			client["id"] = fmt.Sprintf("id-of-%v", client["clientId"])
		}
		for i, mapper := range members(client, "protocolMappers") {
			if mapper["id"] == nil {
				mapper["id"] = fmt.Sprintf("mapper-%d", i)
			}
		}
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	file, err := realmFile(container, realm)
	if err != nil {
		return err
	}
	return os.WriteFile(file, b, 0o644)
}

// members: the objects in the list doc holds as name.
func members(doc map[string]any, name string) []map[string]any {
	list, _ := doc[name].([]any)
	var out []map[string]any
	for _, m := range list {
		if object, ok := m.(map[string]any); ok {
			out = append(out, object)
		}
	}
	return out
}

// memberWith: the object in list whose name is value.
func memberWith(list []map[string]any, name string, value any) (map[string]any, bool) {
	i := slices.IndexFunc(list, func(m map[string]any) bool { return m[name] == value })
	if i < 0 {
		return nil, false
	}
	return list[i], true
}

// realmAdmin answers a request a Keycloak container's admin API was sent with
// the admin's token, by the path below /admin/realms: a realm created or
// deleted, a realm's clients listed, a client created or changed, the account
// it signs in as, and a protocol mapper created on a client or replaced. Any other is 404. Each write is logged
// (adminRecord).
func realmAdmin(container, method, below string, body io.Reader) (status int, answer any, err error) {
	if os.Getenv("FAKERT_DIR") == "" {
		return 0, nil, errors.New("no FAKERT_DIR keeps the realms this issuer holds")
	}
	path := strings.FieldsFunc(below, func(r rune) bool { return r == '/' })
	if len(path) == 0 {
		if method != http.MethodPost {
			return http.StatusNotFound, nil, nil
		}
		status, err = createRealm(container, body)
		return status, nil, err
	}
	realm, rest := path[0], path[1:]
	doc, err := heldRealm(container, realm)
	if errors.Is(err, fs.ErrNotExist) {
		return http.StatusNotFound, nil, nil
	}
	if err != nil {
		return 0, nil, err
	}
	var sent map[string]any
	if method == http.MethodPost || method == http.MethodPut {
		if json.NewDecoder(body).Decode(&sent) != nil {
			return http.StatusBadRequest, nil, nil
		}
	}
	keep := func(status int, write string) (int, any, error) {
		if err := adminRecord(container, write); err != nil {
			return 0, nil, err
		}
		return status, nil, keepRealm(container, realm, doc)
	}

	if len(rest) == 0 && method == http.MethodDelete {
		if err := adminRecord(container, "DELETE /admin/realms "+realm); err != nil {
			return 0, nil, err
		}
		file, err := realmFile(container, realm)
		if err != nil {
			return 0, nil, err
		}
		return http.StatusNoContent, nil, os.Remove(file)
	}
	if len(rest) == 0 || rest[0] != "clients" {
		return http.StatusNotFound, nil, nil
	}
	clients := members(doc, "clients")
	if len(rest) == 1 {
		switch method {
		case http.MethodGet:
			return http.StatusOK, clients, nil
		case http.MethodPost:
			if _, held := memberWith(clients, "clientId", sent["clientId"]); held {
				return http.StatusConflict, nil, nil
			}
			list, _ := doc["clients"].([]any)
			doc["clients"] = append(list, sent)
			return keep(http.StatusCreated, fmt.Sprintf("POST /admin/realms/%s/clients %v", realm, sent["clientId"]))
		}
		return http.StatusNotFound, nil, nil
	}
	client, held := memberWith(clients, "id", rest[1])
	switch {
	case held && len(rest) == 2 && method == http.MethodPut:
		// What is sent replaces what is held, member by member; a member that
		// is not sent stays.
		for name, value := range sent {
			client[name] = value
		}
		return keep(http.StatusNoContent, fmt.Sprintf("PUT /admin/realms/%s/clients/%v", realm, client["clientId"]))
	case held && len(rest) == 3 && rest[2] == "service-account-user" && method == http.MethodGet:
		return http.StatusOK, map[string]any{"id": fmt.Sprintf("account-of-%v", rest[1])}, nil
	}
	if !held || len(rest) < 4 || rest[2] != "protocol-mappers" || rest[3] != "models" {
		return http.StatusNotFound, nil, nil
	}
	mappers := members(client, "protocolMappers")
	written := fmt.Sprintf("/admin/realms/%s/clients/%v/protocol-mappers %v", realm, client["clientId"], sent["name"])
	switch {
	case len(rest) == 4 && method == http.MethodPost:
		if _, held := memberWith(mappers, "name", sent["name"]); held {
			return http.StatusConflict, nil, nil
		}
		list, _ := client["protocolMappers"].([]any)
		client["protocolMappers"] = append(list, sent)
		return keep(http.StatusCreated, "POST "+written)
	case len(rest) == 5 && method == http.MethodPut:
		mapper, held := memberWith(mappers, "id", rest[4])
		if !held {
			return http.StatusNotFound, nil, nil
		}
		clear(mapper)
		for name, value := range sent {
			mapper[name] = value
		}
		return keep(http.StatusNoContent, "PUT "+written)
	}
	return http.StatusNotFound, nil, nil
}

// createRealm keeps the realm document POSTed to a Keycloak container's admin
// API: a realm it then serves beside every other it holds. A realm it holds
// already is 409, as Keycloak answers.
func createRealm(container string, body io.Reader) (int, error) {
	var doc map[string]any
	if json.NewDecoder(body).Decode(&doc) != nil {
		return http.StatusBadRequest, nil
	}
	realm, _ := doc["realm"].(string)
	if realm == "" {
		return http.StatusBadRequest, nil
	}
	if realmHeld(container, realm) {
		return http.StatusConflict, nil
	}
	if err := adminRecord(container, "POST /admin/realms "+realm); err != nil {
		return 0, err
	}
	return http.StatusCreated, keepRealm(container, realm, doc)
}

// clientClaims: what the mappers on client, at realm, put into its access
// token — each hardcoded claim, and its audiences beside Keycloak's own — and
// whether the realm lets the client sign in: it holds it, and nobody has
// switched it off.
func clientClaims(container, realm, client string) (claims map[string]any, admitted bool, err error) {
	doc, err := heldRealm(container, realm)
	if err != nil {
		return nil, false, err
	}
	c, held := memberWith(members(doc, "clients"), "clientId", client)
	if !held || c["enabled"] == false {
		return nil, false, nil
	}
	claims = map[string]any{"azp": client}
	audiences := []any{}
	for _, mapper := range members(c, "protocolMappers") {
		config, _ := mapper["config"].(map[string]any)
		if config["access.token.claim"] != "true" {
			continue
		}
		switch mapper["protocolMapper"] {
		case "oidc-audience-mapper":
			audiences = append(audiences, config["included.custom.audience"])
		case "oidc-hardcoded-claim-mapper":
			name, _ := config["claim.name"].(string)
			value, _ := config["claim.value"].(string)
			claims[name] = value
			if config["jsonType.label"] == "JSON" {
				var parsed any
				if err := json.Unmarshal([]byte(value), &parsed); err != nil {
					return nil, false, fmt.Errorf("the mapper %v of %s: %v", mapper["name"], client, err)
				}
				claims[name] = parsed
			}
		}
	}
	claims["aud"] = append(audiences, "account")
	return claims, true, nil
}
