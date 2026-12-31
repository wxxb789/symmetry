defmodule SymmetryControlWeb.CredentialsTest do
  use SymmetryControlWeb.ConnCase

  alias SymmetryControl.Credentials.TeamCredential

  test "a team credential is released only to a live run fence" do
    world = World.new()
    run = World.run!(world)
    name = Fixtures.unique("credential")

    Repo.insert!(%TeamCredential{
      id: Ecto.UUID.generate(),
      team_id: Fixtures.team().id,
      name: name,
      kind: "ANTHROPIC_API_KEY",
      ciphertext: "secret-value"
    })

    fetch = fn claim_id ->
      query = URI.encode_query(run_id: run.run_id, claim_id: claim_id)
      world.instance.token |> as() |> get("/api/v2/instances/#{world.instance.id}/credentials/#{name}?#{query}")
    end

    assert %{"error" => "run_fence_stale"} = Ecto.UUID.generate() |> fetch.() |> json_response(409)

    assert %{"value" => "secret-value", "provider_key" => "ANTHROPIC_API_KEY"} =
             run.claim_id |> fetch.() |> json_response(200)

    World.travel!(run, :expired)
    assert %{"error" => "run_fence_stale"} = run.claim_id |> fetch.() |> json_response(409)
  end
end
