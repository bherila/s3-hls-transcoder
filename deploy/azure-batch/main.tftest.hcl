# Plans with made-up answers from Azure: no subscription is needed.
mock_provider "azurerm" {
  mock_resource "azurerm_batch_account" {
    defaults = {
      id               = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/video-encoder/providers/Microsoft.Batch/batchAccounts/example"
      account_endpoint = "example.westeurope.batch.azure.com"
    }
  }
  mock_resource "azurerm_batch_pool" {
    defaults = {
      id = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/video-encoder/providers/Microsoft.Batch/batchAccounts/example/pools/video-encoder"
    }
  }
}

mock_provider "azuread" {
  mock_resource "azuread_service_principal" {
    defaults = { object_id = "00000000-0000-0000-0000-000000000003" }
  }
  mock_resource "azuread_application" {
    defaults = {
      id        = "/applications/00000000-0000-0000-0000-000000000001"
      client_id = "00000000-0000-0000-0000-000000000002"
    }
  }
}

variables {
  subscription_id  = "00000000-0000-0000-0000-000000000000"
  location         = "westeurope"
  account_name     = "example"
  image            = "ghcr.io/example/transcoder:1.0.0"
  encoder_env_file = "../encoder.env.example.json"
}

run "host_settings" {
  assert {
    condition     = startswith(output.host_env, "CLOUD_ENCODE_TARGET=https://example.westeurope.batch.azure.com/jobs/video-encoder\nCLOUD_ENCODE_IMAGE=ghcr.io/example/transcoder:1.0.0\n")
    error_message = "Unexpected host settings."
  }
  assert {
    condition     = strcontains(azurerm_batch_pool.encoder.auto_scale[0].formula, "$TargetLowPriorityNodes = min(2, tasks);") && strcontains(azurerm_batch_pool.encoder.auto_scale[0].formula, "$TargetDedicatedNodes = 0;")
    error_message = "The pool must hold Spot machines only, up to max_machines."
  }
}
