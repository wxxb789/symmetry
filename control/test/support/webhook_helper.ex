defmodule SymmetryControl.Webhooks.Helper do
  @moduledoc """
  Reviewer setup and provider request signing shared by the webhook tests.
  """

  import SymmetryControl.Db
  import SymmetryControl.TestEnv

  alias SymmetryControl.Fixtures

  @doc "Turns the PR reviewer on (global env) and enrolls the live dedicated GitHub poster."
  def enable_reviewer! do
    put_env(:pr_review,
      enabled: true,
      endpoint: "http://127.0.0.1:9/review",
      api_key: "review-key",
      automation_actors: [],
      providers: %{github: %{base_url: "http://127.0.0.1:9", token: "gh-token"}}
    )

    poster = Fixtures.enroll(Fixtures.user(), %{instance_kind: "automation"})

    update!("instances", [id: poster.id],
      dedicated_poster: true,
      poster_provider: "github",
      poster_actor: "symmetry-bot",
      last_heartbeat_at: DateTime.utc_now()
    )
  end

  @doc "`pull_request` event headers for `body`, signed with the trigger's secret."
  def github_headers(trigger, secret, delivery, body) do
    signature = Base.encode16(:crypto.mac(:hmac, :sha256, secret, body), case: :lower)

    [
      {"x-github-event", "pull_request"},
      {"x-github-hook-id", trigger.subscription_id},
      {"x-github-delivery", delivery},
      {"x-hub-signature-256", "sha256=" <> signature}
    ]
  end

  def azure_authorization(secret), do: "Basic " <> Base.encode64("hook:" <> secret)
end
