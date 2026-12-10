defmodule SymmetryControl.Automation.Trigger do
  @moduledoc false

  use Ecto.Schema

  @primary_key {:id, :binary_id, autogenerate: false}
  schema "automation_triggers" do
    field :repository_id, :binary_id
    field :provider, :string
    field :subscription_id, :string
    field :organization, :string
    field :project_name, :string
    field :secret_ciphertext, SymmetryControl.Vault.Binary
    field :secret_sha256, :binary
    field :trigger_policy_rev, :integer
    field :enabled, :boolean, default: true
  end
end
