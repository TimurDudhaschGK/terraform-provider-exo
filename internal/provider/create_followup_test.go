package provider

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// runCreate runs r.Create for a configuration that sets exactly the attributes
// in set: they are known in the plan and the config, every other attribute is
// unknown in the plan and null in the config, as Terraform sends an
// unconfigured Optional+Computed attribute. r must already hold a (fake) client.
func runCreate(t *testing.T, r resource.Resource, set map[string]attr.Value) resource.CreateResponse {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var sr resource.SchemaResponse
	r.Schema(ctx, resource.SchemaRequest{}, &sr)
	objType := sr.Schema.Type().TerraformType(ctx).(tftypes.Object)
	unknown, null := map[string]tftypes.Value{}, map[string]tftypes.Value{}
	for name, ty := range objType.AttributeTypes {
		unknown[name] = tftypes.NewValue(ty, tftypes.UnknownValue)
		null[name] = tftypes.NewValue(ty, nil)
	}
	plan := tfsdk.Plan{Schema: sr.Schema, Raw: tftypes.NewValue(objType, unknown)}
	config := tfsdk.Plan{Schema: sr.Schema, Raw: tftypes.NewValue(objType, null)}
	for name, value := range set {
		if d := plan.SetAttribute(ctx, path.Root(name), value); d.HasError() {
			t.Fatal(d)
		}
		if d := config.SetAttribute(ctx, path.Root(name), value); d.HasError() {
			t.Fatal(d)
		}
	}
	req := resource.CreateRequest{Plan: plan, Config: tfsdk.Config{Schema: sr.Schema, Raw: config.Raw}}
	resp := resource.CreateResponse{State: tfsdk.State{Schema: sr.Schema, Raw: tftypes.NewValue(objType, nil)}}
	r.Create(ctx, req, &resp)
	return resp
}

// fakeMailbox answers New-/Get-/Set-Mailbox for one shared mailbox and applies
// what Set-Mailbox sends, so a read after the write shows it.
func fakeMailbox() func(string, map[string]any) []map[string]any {
	var mu sync.Mutex
	obj := map[string]any{
		"Identity": "example-shared", "Guid": "0a0e3a55-21c1-4a5b-9d0a-6f6d4f5b7c01", "Name": "example-shared",
		"DisplayName": "Example Shared", "RecipientTypeDetails": "SharedMailbox",
		"PrimarySmtpAddress": "example-shared@contoso.com", "AccountDisabled": true,
		"HiddenFromAddressListsEnabled": false,
		"EmailAddresses":                []any{"SMTP:example-shared@contoso.com"},
		"GrantSendOnBehalfTo":           []any{},
	}
	return func(cmdlet string, params map[string]any) []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		switch cmdlet {
		case "Set-Mailbox":
			for _, key := range []string{"HiddenFromAddressListsEnabled", "EmailAddresses", "GrantSendOnBehalfTo"} {
				if v, ok := params[key]; ok {
					obj[key] = v
				}
			}
			return nil
		case "New-Mailbox", "Get-Mailbox":
			out := map[string]any{}
			for k, v := range obj {
				out[k] = v
			}
			return []map[string]any{out}
		}
		return nil
	}
}

func cmdlets(calls []fakeCall) string {
	var names []string
	for _, c := range calls {
		names = append(names, c.Cmdlet)
	}
	return strings.Join(names, " ")
}

func stringSet(values ...string) types.Set {
	elems := make([]attr.Value, len(values))
	for i, v := range values {
		elems[i] = types.StringValue(v)
	}
	return types.SetValueMust(types.StringType, elems)
}

var sharedMailboxWithSetOnlyAttributes = map[string]attr.Value{
	"name":                              types.StringValue("example-shared"),
	"display_name":                      types.StringValue("Example Shared"),
	"primary_smtp_address":              types.StringValue("example-shared@contoso.com"),
	"shared":                            types.BoolValue(true),
	"hidden_from_address_lists_enabled": types.BoolValue(true),
	"email_addresses":                   stringSet("SMTP:example-shared@contoso.com", "smtp:example-alias@contoso.com"),
	"grant_send_on_behalf_to":           stringSet("Some Recipient"),
}

// Attributes that only Set-Mailbox accepts are written in the same Create.
func TestMailboxCreateAppliesSetOnlyAttributes(t *testing.T) {
	c, fake := newFakeClient(t, fakeMailbox())
	resp := runCreate(t, &mailboxResource{client: c}, sharedMailboxWithSetOnlyAttributes)
	if resp.Diagnostics.HasError() || resp.Diagnostics.WarningsCount() != 0 {
		t.Fatal(resp.Diagnostics)
	}
	var set *fakeCall
	for _, call := range fake.Calls() {
		if call.Cmdlet == "Set-Mailbox" {
			if set != nil {
				t.Fatalf("more than one Set-Mailbox: %s", cmdlets(fake.Calls()))
			}
			set = &call
		}
	}
	if set == nil {
		t.Fatalf("no Set-Mailbox after New-Mailbox: %s", cmdlets(fake.Calls()))
	}
	if set.Params["Identity"] != "example-shared" || set.Params["HiddenFromAddressListsEnabled"] != true {
		t.Errorf("Set-Mailbox params: %v", set.Params)
	}
	if got, ok := set.Params["EmailAddresses"].([]any); !ok || len(got) != 2 {
		t.Errorf("EmailAddresses: %v", set.Params["EmailAddresses"])
	}
	if got, ok := set.Params["GrantSendOnBehalfTo"].([]any); !ok || len(got) != 1 || got[0] != "Some Recipient" {
		t.Errorf("GrantSendOnBehalfTo: %v", set.Params["GrantSendOnBehalfTo"])
	}
	// What New-Mailbox took, and what already matches, is not sent again.
	for _, key := range []string{"Name", "DisplayName", "PrimarySmtpAddress", "Shared", "AccountDisabled"} {
		if _, sent := set.Params[key]; sent {
			t.Errorf("Set-Mailbox must not send %s: %v", key, set.Params)
		}
	}
	var state mailboxModel
	if d := resp.State.Get(context.Background(), &state); d.HasError() {
		t.Fatal(d)
	}
	if !state.HiddenFromAddressListsEnabled.ValueBool() || len(state.EmailAddresses.Elements()) != 2 || len(state.GrantSendOnBehalfTo.Elements()) != 1 {
		t.Errorf("state: hidden=%v addresses=%v delegates=%v", state.HiddenFromAddressListsEnabled, state.EmailAddresses, state.GrantSendOnBehalfTo)
	}
}

// Without a configured Set-only attribute there is no second call.
func TestMailboxCreateSkipsSetWithoutSetOnlyAttributes(t *testing.T) {
	c, fake := newFakeClient(t, fakeMailbox())
	resp := runCreate(t, &mailboxResource{client: c}, map[string]attr.Value{
		"name":         types.StringValue("example-shared"),
		"display_name": types.StringValue("Example Shared"),
		"shared":       types.BoolValue(true),
	})
	if resp.Diagnostics.HasError() || resp.Diagnostics.WarningsCount() != 0 {
		t.Fatal(resp.Diagnostics)
	}
	if got := cmdlets(fake.Calls()); got != "New-Mailbox Get-Mailbox" {
		t.Errorf("want New-Mailbox and one read, got %s", got)
	}
}

// A configured Set-only attribute is sent before the object is read, also
// when New-Mailbox already left the configured value: nothing is read yet to
// compare with.
func TestMailboxCreateSendsConfiguredValuesBeforeTheRead(t *testing.T) {
	c, fake := newFakeClient(t, fakeMailbox())
	resp := runCreate(t, &mailboxResource{client: c}, map[string]attr.Value{
		"name":                              types.StringValue("example-shared"),
		"display_name":                      types.StringValue("Example Shared"),
		"shared":                            types.BoolValue(true),
		"account_disabled":                  types.BoolValue(true),  // what a new shared mailbox has
		"hidden_from_address_lists_enabled": types.BoolValue(false), // the default
	})
	if resp.Diagnostics.HasError() || resp.Diagnostics.WarningsCount() != 0 {
		t.Fatal(resp.Diagnostics)
	}
	calls := fake.Calls()
	if got := cmdlets(calls); !strings.HasPrefix(got, "New-Mailbox Set-Mailbox Get-Mailbox") || strings.Count(got, "Set-Mailbox") != 1 {
		t.Fatalf("want New, one Set, then the read, got %s", got)
	}
	if set := calls[1].Params; set["AccountDisabled"] != true || set["HiddenFromAddressListsEnabled"] != false {
		t.Errorf("Set-Mailbox params: %v", set)
	}
}

// A failed follow-up Set-Mailbox must not fail the create. Terraform taints a
// resource whose create returned an error and replaces it on the next apply,
// which would delete the mailbox that was just created. The create therefore
// succeeds with a warning and saves the state; the next refresh reads the real
// values, and the next plan shows the missing settings as an in-place update.
func TestMailboxCreateSurvivesFailedFollowUp(t *testing.T) {
	c, fake := newFakeClient(t, fakeMailbox())
	fake.FailCmdlet("Set-Mailbox", "the follow-up was refused")
	r := &mailboxResource{client: c}
	resp := runCreate(t, r, sharedMailboxWithSetOnlyAttributes)
	if resp.Diagnostics.HasError() {
		t.Fatalf("create must not return an error after New-Mailbox succeeded: %v", resp.Diagnostics)
	}
	if resp.Diagnostics.WarningsCount() != 1 || !strings.Contains(resp.Diagnostics.Warnings()[0].Detail(), "the follow-up was refused") {
		t.Fatalf("want one warning carrying the error, got %v", resp.Diagnostics)
	}
	if resp.State.Raw.IsNull() {
		t.Fatal("the created mailbox must be in the state")
	}
	if got := cmdlets(fake.Calls()); strings.Contains(got, "Remove-Mailbox") || strings.Count(got, "Set-Mailbox") != 1 {
		t.Errorf("calls: %s", got)
	}
	// The next refresh shows what the tenant really has, so the next plan retries.
	var state mailboxModel
	if d := resp.State.Get(context.Background(), &state); d.HasError() {
		t.Fatal(d)
	}
	refreshed := runRead(t, r, state)
	if refreshed.HiddenFromAddressListsEnabled.ValueBool() || len(refreshed.EmailAddresses.Elements()) != 1 {
		t.Errorf("refresh must read the real values: hidden=%v addresses=%v", refreshed.HiddenFromAddressListsEnabled, refreshed.EmailAddresses)
	}
}
