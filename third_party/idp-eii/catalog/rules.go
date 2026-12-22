package catalog

import "encoding/json"

type Catalog struct {
	CatalogID  string                       `json:"catalogId"`
	Version    string                       `json:"version"`
	Components map[string]map[string]string `json:"components"`
	Paths      map[string]string            `json:"paths"`
}

var Rules Catalog

func init() {
	if err := json.Unmarshal(CatalogJSON, &Rules); err != nil {
		panic(err)
	}
}
