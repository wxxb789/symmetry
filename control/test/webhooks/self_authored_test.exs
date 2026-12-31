defmodule SymmetryControl.Webhooks.SelfAuthoredTest do
  # async: false - configures automation actors through global application env.
  use SymmetryControl.DataCase, async: false

  alias SymmetryControl.Webhooks
  alias SymmetryControl.Webhooks.Helper

  @guid "a1b2c3d4-e5f6-4700-8000-000000000099"
  @action_key "gdd:stage:publish:recorded0001"

  setup do
    put_env(:pr_review, enabled: false, automation_actors: ["symmetry-bot", @guid], providers: %{})
    project_id = Fixtures.project()
    %{task: task} = Fixtures.task(project_id, Fixtures.user())
    %{project_id: project_id, task_id: task.id}
  end

  defp published(ctx, receipt, destination) do
    insert!("gdd_stage_intents", %{
      task_id: ctx.task_id,
      mode_generation: 1,
      stage: "publish",
      subject_commit_oid: Fixtures.oid(),
      contract_rev: 1,
      check_policy_sha256: :crypto.hash(:sha256, "policy"),
      action_key: @action_key,
      state: "succeeded",
      remote_receipt: receipt,
      destination: destination
    })
  end

  defp marker(key \\ @action_key), do: "<!-- symmetry-action-key: #{key} -->\nAutomated PR"

  test "a GitHub PR is ignored only for the automation actor, repository and number of a recorded publish", ctx do
    repository = row!("repositories", id: Fixtures.repository(ctx.project_id))
    other = row!("repositories", id: Fixtures.repository(ctx.project_id))

    receipt = %{"provider" => "github", "pr_number" => 14, "actor" => "symmetry-bot"}
    intent = published(ctx, receipt, %{"provider" => "github", "repository" => repository.full_name})

    status = fn overrides ->
      opts = Map.merge(%{repository: repository, author: "symmetry-bot", number: 14, body: marker()}, overrides)
      {trigger, secret} = Fixtures.trigger(opts.repository.id)

      body =
        Jason.encode!(%{
          "action" => "opened",
          "repository" => %{"full_name" => opts.repository.full_name},
          "pull_request" => %{
            "number" => opts.number,
            "body" => opts.body,
            "user" => %{"login" => opts.author},
            "base" => %{"sha" => Fixtures.oid()},
            "head" => %{"sha" => Fixtures.oid()}
          }
        })

      headers = Helper.github_headers(trigger, secret, Fixtures.unique("delivery"), body)

      {:ok, result} = Webhooks.ingest(:github, body, headers)
      result.status
    end

    assert status.(%{}) == :ignored

    for near_miss <- [
          %{author: "mallory"},
          %{number: 15},
          %{body: marker("gdd:stage:publish:forged000000")},
          %{body: "no marker"},
          %{repository: other}
        ] do
      assert status.(near_miss) == :accepted, inspect(near_miss)
    end

    # Without an observed actor the destination's expectation is not evidence.
    update!("gdd_stage_intents", [id: intent], remote_receipt: Map.delete(receipt, "actor"))
    assert status.(%{number: 14}) == :accepted
  end

  test "Azure suppression matches a GUID actor even when a uniqueName is present", ctx do
    repository = row!("repositories", id: Fixtures.repository(ctx.project_id, %{provider: "azure_devops"}))

    {trigger, secret} =
      Fixtures.trigger(repository.id, %{provider: "azure_devops", organization: "acme", project_name: "project"})

    published(
      ctx,
      %{"provider" => "azure_devops", "pr_number" => 7, "actor" => @guid},
      %{"provider" => "azure_devops", "repository_id" => repository.external_id}
    )

    body =
      Jason.encode!(%{
        "subscriptionId" => trigger.subscription_id,
        "notificationId" => 1,
        "eventType" => "git.pullrequest.created",
        "resource" => %{
          "pullRequestId" => 7,
          "description" => marker(),
          "createdBy" => %{"uniqueName" => "dev@example.com", "id" => @guid},
          "repository" => %{"id" => repository.external_id, "remoteUrl" => "https://dev.azure.com/acme/project/_git/repo"}
        }
      })

    headers = [{"authorization", Helper.azure_authorization(secret)}]

    assert {:ok, %{status: :ignored}} = Webhooks.ingest(:azure_devops, body, headers, scheme: :https)
  end
end
