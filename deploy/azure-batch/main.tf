# Cloud encoding on Azure Spot machines, run by Azure Batch. The pool grows from
# zero when there are jobs and shrinks back. See ../README.md for the steps.

terraform {
  required_version = ">= 1.9"
  required_providers {
    azurerm = {
      source  = "hashicorp/azurerm"
      version = "~> 5.0"
    }
    azuread = {
      source  = "hashicorp/azuread"
      version = "~> 3.0"
    }
  }
}

provider "azurerm" {
  subscription_id = var.subscription_id
  features {}
}

variable "subscription_id" {
  description = "Azure subscription."
  type        = string
}

variable "location" {
  description = "Azure region. One near the buckets is fastest."
  type        = string
}

variable "account_name" {
  description = "Batch account name: 3 to 24 lowercase letters and digits, unique in the region."
  type        = string
  validation {
    condition     = can(regex("^[a-z0-9]{3,24}$", var.account_name))
    error_message = "Use 3 to 24 lowercase letters and digits."
  }
}

variable "name" {
  description = "Name of everything else."
  type        = string
  default     = "video-encoder"
}

variable "image" {
  description = "The transcoder image, by version tag or digest. Must be the version the host runs."
  type        = string
}

variable "vm_size" {
  description = "Machine for one encode. Choose one with a local temporary disk: it holds the source and its output."
  type        = string
  default     = "Standard_D8ads_v5"
}

variable "max_machines" {
  description = "Most Spot machines at once. This is the spending limit on Azure's side."
  type        = number
  default     = 2
}

variable "encoder_env_file" {
  description = "JSON file with the encoder's environment (../encoder.env.example.json)."
  type        = string
  default     = "../encoder.env.json"
}

locals {
  encoder_env = sensitive(jsondecode(file(var.encoder_env_file)))
}

resource "azurerm_resource_group" "encoder" {
  name     = var.name
  location = var.location
}

resource "azurerm_batch_account" "encoder" {
  name                 = var.account_name
  resource_group_name  = azurerm_resource_group.encoder.name
  location             = azurerm_resource_group.encoder.location
  pool_allocation_mode = "BatchService"
}

resource "azurerm_batch_pool" "encoder" {
  name                = var.name
  resource_group_name = azurerm_resource_group.encoder.name
  account_name        = azurerm_batch_account.encoder.name
  vm_size             = var.vm_size
  node_agent_sku_id   = "batch.node.ubuntu 22.04"
  max_tasks_per_node  = 1

  storage_image_reference {
    publisher = "microsoft-dsvm"
    offer     = "ubuntu-hpc"
    sku       = "2204"
    version   = "latest"
  }

  # The image is fetched while a machine starts.
  container_configuration {
    type                  = "DockerCompatible"
    container_image_names = [var.image]
  }

  auto_scale {
    evaluation_interval = "PT5M" # the shortest Batch allows
    formula             = <<-EOT
      samples = $PendingTasks.GetSamplePercent(TimeInterval_Minute * 5);
      tasks = samples < 50 ? max(0, $PendingTasks.GetSample(1)) : max($PendingTasks.GetSample(1), avg($PendingTasks.GetSample(TimeInterval_Minute * 5)));
      $TargetDedicatedNodes = 0;
      $TargetLowPriorityNodes = min(${var.max_machines}, tasks);
      $NodeDeallocationOption = taskcompletion;
    EOT
  }
}

# The host adds one task per video to this job. Changing the encoder's settings
# replaces it, which stops running encodes.
resource "azurerm_batch_job" "encoder" {
  name                          = var.name
  batch_pool_id                 = azurerm_batch_pool.encoder.id
  task_retry_maximum            = 0
  common_environment_properties = local.encoder_env
}

# The host's own credentials: they can add tasks and nothing else.
resource "azuread_application" "host" {
  display_name = "${var.name}-host"
}

resource "azuread_service_principal" "host" {
  client_id = azuread_application.host.client_id
}

resource "azuread_application_password" "host" {
  application_id = azuread_application.host.id
}

resource "azurerm_role_assignment" "host" {
  scope                = azurerm_batch_account.encoder.id
  role_definition_name = "Azure Batch Job Submitter"
  principal_id         = azuread_service_principal.host.object_id
}

output "host_env" {
  description = "Settings for the host. Read them with: terraform output -raw host_env"
  sensitive   = true
  value       = <<-EOT
    CLOUD_ENCODE_TARGET=https://${azurerm_batch_account.encoder.account_endpoint}/jobs/${azurerm_batch_job.encoder.name}
    CLOUD_ENCODE_IMAGE=${var.image}
    CLOUD_ENCODE_TENANT_ID=${azuread_service_principal.host.application_tenant_id}
    CLOUD_ENCODE_CLIENT_ID=${azuread_application.host.client_id}
    CLOUD_ENCODE_CLIENT_SECRET=${azuread_application_password.host.value}
  EOT
}
