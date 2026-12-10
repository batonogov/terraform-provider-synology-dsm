package main

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/batonogov/terraform-provider-synology-dsm/internal/acctest"
	"github.com/batonogov/terraform-provider-synology-dsm/internal/client"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

const registryCredentialConfig = `
resource "dsm_registry_credential" "test" {
  url                      = "https://registry.example.com"
  name                     = "registry.example.com"
  username                 = "robot$terraform"
  password_wo              = "throwaway-password"
  password_wo_version      = 1
  enable_trust_self_signed = false
}
`

// TestAccRegistryCredential_basic creates a registry entry, checks it back
// (the password must never surface), imports it by URL, and verifies the
// destroy removed it from the registry list.
func TestAccRegistryCredential_basic(t *testing.T) {
	acctest.TestAccPreCheckRegistry(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.TestAccProviderFactories(),
		CheckDestroy:             registryCredentialDestroyed(t),
		Steps: []resource.TestStep{
			{
				Config: acctest.ComposeTestResourceConfig(registryCredentialConfig),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("dsm_registry_credential.test", "id", "https://registry.example.com"),
					resource.TestCheckResourceAttr("dsm_registry_credential.test", "url", "https://registry.example.com"),
					resource.TestCheckResourceAttr("dsm_registry_credential.test", "name", "registry.example.com"),
					resource.TestCheckResourceAttr("dsm_registry_credential.test", "username", "robot$terraform"),
				),
			},
			{
				ResourceName:      "dsm_registry_credential.test",
				ImportState:       true,
				ImportStateId:     "https://registry.example.com",
				ImportStateVerify: true,
			},
		},
	})
}

// registryCredentialDestroyed asserts the entry is gone from the registry
// list. The credentials themselves are never pulled: only existence matters.
func registryCredentialDestroyed(t *testing.T) resource.TestCheckFunc {
	t.Helper()
	return func(s *terraform.State) error {
		c := acctest.NewTestClient(t)
		ctx := context.Background()
		for _, rs := range s.RootModule().Resources {
			if rs.Type != "dsm_registry_credential" {
				continue
			}
			if _, err := c.GetRegistryByURL(ctx, rs.Primary.Attributes["url"]); err == nil {
				return fmt.Errorf("registry %q still exists", rs.Primary.Attributes["url"])
			} else if !errors.Is(err, client.ErrRegistryNotFound) {
				return fmt.Errorf("read registry after destroy: %w", err)
			}
		}
		return nil
	}
}

const registryCredentialRotatedConfig = `
resource "dsm_registry_credential" "test" {
  url                      = "https://registry.example.com"
  name                     = "registry.example.com"
  username                 = "robot$terraform"
  password_wo              = "rotated-password"
  password_wo_version      = 2
  enable_trust_self_signed = false
}
`

// TestAccRegistryCredential_rotate pins the rotation contract of issue #145:
// bumping password_wo_version must plan a replace (delete-and-recreate, the
// same edit Container Manager's own UI does), never an in-place update —
// DSM has no update call, so an in-place update would silently keep the old
// password on the NAS.
func TestAccRegistryCredential_rotate(t *testing.T) {
	acctest.TestAccPreCheckRegistry(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.TestAccProviderFactories(),
		CheckDestroy:             registryCredentialDestroyed(t),
		Steps: []resource.TestStep{
			{
				Config: acctest.ComposeTestResourceConfig(registryCredentialConfig),
			},
			{
				Config: acctest.ComposeTestResourceConfig(registryCredentialRotatedConfig),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{expectRegistryCredentialReplace()},
				},
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("dsm_registry_credential.test", "password_wo_version", "2"),
				),
			},
		},
	})
}

// planCheckFunc adapts a bare function to plancheck.PlanCheck.
type planCheckFunc func(context.Context, plancheck.CheckPlanRequest, *plancheck.CheckPlanResponse)

func (f planCheckFunc) CheckPlan(ctx context.Context, req plancheck.CheckPlanRequest, resp *plancheck.CheckPlanResponse) {
	f(ctx, req, resp)
}

// expectRegistryCredentialReplace asserts the plan replaces the test entry
// instead of updating it in place.
func expectRegistryCredentialReplace() plancheck.PlanCheck {
	const addr = "dsm_registry_credential.test"
	return planCheckFunc(func(_ context.Context, req plancheck.CheckPlanRequest, resp *plancheck.CheckPlanResponse) {
		for _, rc := range req.Plan.ResourceChanges {
			if rc.Address != addr || rc.Change == nil {
				continue
			}
			if rc.Change.Actions.Replace() {
				return
			}
			resp.Error = fmt.Errorf("expected planned action replace for %s, got %v", addr, rc.Change.Actions)
			return
		}
		resp.Error = fmt.Errorf("resource %s not found in plan", addr)
	})
}
