defmodule SymmetryControl.AutomationFixtures do
  @moduledoc false

  alias SymmetryControl.Automation.Trigger
  alias SymmetryControl.Repo

  def repository(project_id, attrs \\ %{}) do
    id = Ecto.UUID.generate()

    Repo.insert_all("repositories", [
      %{
        id: Ecto.UUID.dump!(id),
        project_id: Ecto.UUID.dump!(project_id),
        provider: Map.get(attrs, :provider, "github"),
        external_id: Map.get(attrs, :external_id, "repo-#{id}"),
        full_name: Map.get(attrs, :full_name, "acme/widgets"),
        default_branch: "main"
      }
    ])

    id
  end

  def trigger(repository_id, attrs \\ %{}) do
    secret = Map.get(attrs, :secret, "hook-secret-#{Ecto.UUID.generate()}")

    trigger =
      Repo.insert!(%Trigger{
        id: Ecto.UUID.generate(),
        repository_id: repository_id,
        provider: Map.get(attrs, :provider, "github"),
        subscription_id: Map.get(attrs, :subscription_id, "hook-#{Ecto.UUID.generate()}"),
        organization: Map.get(attrs, :organization),
        project_name: Map.get(attrs, :project_name),
        secret_ciphertext: secret,
        secret_sha256: :crypto.hash(:sha256, secret),
        trigger_policy_rev: Map.get(attrs, :trigger_policy_rev, 1),
        enabled: true
      })

    {trigger, secret}
  end
end
