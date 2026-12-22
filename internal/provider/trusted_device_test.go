package provider

import (
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// configureProvider runs Configure with the given attributes, leaving every
// other one null, and returns its diagnostics.
func configureProvider(t *testing.T, attrs map[string]string) diag.Diagnostics {
	t.Helper()
	p := New("test")()

	var schemaResp provider.SchemaResponse
	p.Schema(t.Context(), provider.SchemaRequest{}, &schemaResp)
	objectType := schemaResp.Schema.Type().TerraformType(t.Context()).(tftypes.Object)

	values := make(map[string]tftypes.Value, len(objectType.AttributeTypes))
	for name, typ := range objectType.AttributeTypes {
		values[name] = tftypes.NewValue(typ, nil)
		if v, ok := attrs[name]; ok {
			values[name] = tftypes.NewValue(typ, v)
		}
	}

	var resp provider.ConfigureResponse
	p.Configure(t.Context(), provider.ConfigureRequest{
		Config: tfsdk.Config{Raw: tftypes.NewValue(objectType, values), Schema: schemaResp.Schema},
	}, &resp)
	return resp.Diagnostics
}

// twoFactorMock is a DSM that accepts one trusted device and nothing else.
func twoFactorMock(t *testing.T) string {
	t.Helper()
	return dsmMock(t, func(_, _ string, r *http.Request, w http.ResponseWriter) {
		if r.PostFormValue("device_name") == "terraform" && r.PostFormValue("device_id") == "good-id" {
			writeData(w, map[string]string{"sid": "s", "synotoken": "t"})
			return
		}
		writeAPIFailure(w, 403)
	}).URL
}

func TestConfigure_TrustedDevice(t *testing.T) {
	for _, tc := range []struct {
		name    string
		attrs   map[string]string
		env     map[string]string
		wantErr string // empty: Configure succeeds
	}{
		{
			name:  "from the configuration",
			attrs: map[string]string{"device_name": "terraform", "device_id": "good-id"},
		},
		{
			name: "from the environment",
			env:  map[string]string{"SYNOLOGY_DSM_DEVICE_NAME": "terraform", "SYNOLOGY_DSM_DEVICE_ID": "good-id"},
		},
		{
			name:  "the configuration wins over the environment",
			attrs: map[string]string{"device_id": "good-id"},
			env:   map[string]string{"SYNOLOGY_DSM_DEVICE_NAME": "terraform", "SYNOLOGY_DSM_DEVICE_ID": "other-id"},
		},
		{
			name:    "missing",
			wantErr: "Register a trusted device",
		},
		{
			name:    "refused",
			attrs:   map[string]string{"device_name": "terraform", "device_id": "removed-id"},
			wantErr: "did not accept the configured trusted device",
		},
		{
			name:    "name without id",
			attrs:   map[string]string{"device_name": "terraform"},
			wantErr: "must be set together",
		},
		{
			name:    "id without name",
			attrs:   map[string]string{"device_id": "good-id"},
			wantErr: "must be set together",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SYNOLOGY_DSM_DEVICE_NAME", tc.env["SYNOLOGY_DSM_DEVICE_NAME"])
			t.Setenv("SYNOLOGY_DSM_DEVICE_ID", tc.env["SYNOLOGY_DSM_DEVICE_ID"])

			attrs := map[string]string{"host": twoFactorMock(t), "username": "admin", "password": "password"}
			for k, v := range tc.attrs {
				attrs[k] = v
			}
			diags := configureProvider(t, attrs)

			if tc.wantErr == "" {
				if diags.HasError() {
					t.Fatalf("unexpected error: %v", diags)
				}
				return
			}
			if !diags.HasError() {
				t.Fatalf("want an error containing %q, got none", tc.wantErr)
			}
			detail := diags.Errors()[0].Detail()
			if !strings.Contains(detail, tc.wantErr) {
				t.Errorf("want an error containing %q, got: %s", tc.wantErr, detail)
			}
			if id := tc.attrs["device_id"]; id != "" && strings.Contains(detail, id) {
				t.Errorf("the error quotes the device id: %s", detail)
			}
		})
	}
}
