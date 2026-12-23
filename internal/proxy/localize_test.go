package proxy

import "testing"

// Only the fields DHIS2 fills with links to itself are pointed at the hub; a link to
// central that someone entered stays as it is (review O-23).
func TestLocalizeLinks(t *testing.T) {
	bases := []string{"https://central.example.org/dhis", "http://central.example.org/dhis"}
	const hub = "http://dhis2.local"
	for _, c := range []struct{ name, in, want string }{
		{"a pager", `{"pager":{"page":1,"nextPage":"https://central.example.org/dhis/api/tracker/events?page=2"}}`,
			`{"pager":{"page":1,"nextPage":"http://dhis2.local/api/tracker/events?page=2"}}`},
		{"the other scheme, with spaces", `{"contextPath" : "http://central.example.org/dhis"}`, `{"contextPath" : "http://dhis2.local"}`},
		{"system info", `{"contextPath":"https://central.example.org/dhis","instanceBaseUrl":"https://central.example.org/dhis"}`,
			`{"contextPath":"http://dhis2.local","instanceBaseUrl":"http://dhis2.local"}`},
		{"several links", `[{"href":"https://central.example.org/dhis/a"},{"href":"https://central.example.org/dhis/b","launchUrl":"https://central.example.org/dhis/c"}]`,
			`[{"href":"http://dhis2.local/a"},{"href":"http://dhis2.local/b","launchUrl":"http://dhis2.local/c"}]`},
		{"a data value", `{"dataValues":[{"dataElement":"x","value":"https://central.example.org/dhis/api/documents/y"}]}`, ""},
		{"a value that quotes a link field", `{"value":"{\"href\":\"https://central.example.org/dhis/a\"}"}`, ""},
		{"an org unit's own page", `{"url":"https://central.example.org/dhis/x"}`, ""},
		{"another server", `{"href":"https://central.example.org/dhis2/x","location":"https://elsewhere.example/"}`, ""},
	} {
		if c.want == "" {
			c.want = c.in
		}
		if got := string(localizeLinks([]byte(c.in), bases, hub)); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, c.want)
		}
	}
}
