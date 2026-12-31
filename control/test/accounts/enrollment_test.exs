defmodule SymmetryControlWeb.EnrollmentTest do
  @moduledoc "Redeeming a delegated enrollment proof for an instance token."
  use SymmetryControlWeb.ConnCase

  alias Phoenix.Socket.Broadcast
  alias SymmetryControl.Accounts
  alias SymmetryControl.EntraStub
  alias SymmetryControl.Workrooms.Notify

  setup do
    EntraStub.ensure_jwks!()
    user = Fixtures.user()
    %{user: user, fingerprint: Fixtures.unique("machine")}
  end

  defp proof(user, claims \\ %{}),
    do: EntraStub.enrollment_token(Map.merge(%{"tid" => user.entra_tid, "oid" => user.entra_oid}, claims))

  defp enroll(access_token, fingerprint) do
    body =
      [machine_fingerprint: fingerprint]
      |> Fixtures.instance_attrs()
      |> Map.merge(%{schema_version: "symmetry.v2.enroll_request", access_token: access_token})

    json_post(api_conn(), "/api/v2/instances/enroll", body)
  end

  test "a delegated Instance.Enroll access token enrolls an instance", context do
    assert %{"instance_token" => "sym_inst_" <> _ = token, "token_expires_at" => expires_at} =
             context.user |> proof() |> enroll(context.fingerprint) |> json_response(201)

    assert {:ok, _, 0} = DateTime.from_iso8601(expires_at)
    assert {:ok, _} = Accounts.authenticate_instance(token)
  end

  test "a proof of the wrong token class is refused as unauthorized", context do
    browser = EntraStub.id_token(%{"tid" => context.user.entra_tid, "oid" => context.user.entra_oid})

    assert %{"error" => "invalid_enrollment_token_class"} =
             browser |> enroll(context.fingerprint) |> json_response(401)

    assert %{"context" => %{"code" => "token_expired"}} =
             context.user
             |> proof(%{"exp" => System.system_time(:second) - 600})
             |> enroll(context.fingerprint)
             |> json_response(401)
  end

  test "replaying a proof returns the original credential for as long as the proof is acceptable", context do
    # Already past `exp` but inside the clock skew window.
    proof = proof(context.user, %{"exp" => System.system_time(:second) - 10})
    first = proof |> enroll(context.fingerprint) |> json_response(201)

    # Another enrollment purges expired receipts; this one must survive it.
    assert context.user |> proof() |> enroll(Fixtures.unique("machine")) |> json_response(201)

    replay = proof |> enroll(context.fingerprint) |> json_response(200)
    assert Map.take(replay, ["instance_id", "instance_token"]) == Map.take(first, ["instance_id", "instance_token"])
    assert count("instances", machine_fingerprint: context.fingerprint) == 1
  end

  test "a proof whose credential was since rotated never returns the old bearer", context do
    old = proof(context.user)
    %{"instance_token" => first} = old |> enroll(context.fingerprint) |> json_response(201)

    %{"instance_token" => rotated} = context.user |> proof() |> enroll(context.fingerprint) |> json_response(201)
    assert rotated != first

    response = old |> enroll(context.fingerprint) |> json_response(409)
    assert response["error"] == "enrollment_proof_superseded"
    refute inspect(response) =~ first
  end

  test "each user gets a bounded number of proofs per hour", context do
    %{"instance_id" => instance_id} = context.user |> proof() |> enroll(context.fingerprint) |> json_response(201)

    # Fill the hour up to one below the limit, plus one receipt that has aged out.
    for age <- List.duplicate(0, 18) ++ [3_700] do
      insert!("enrollment_receipts", %{
        proof_sha256: :crypto.strong_rand_bytes(32),
        enrolling_user_id: context.user.id,
        instance_id: instance_id,
        issued_token_ciphertext: "unused",
        proof_expires_at: DateTime.shift(DateTime.utc_now(), hour: 1),
        inserted_at: DateTime.shift(DateTime.utc_now(), second: -age)
      })
    end

    assert context.user |> proof() |> enroll(context.fingerprint) |> json_response(201)

    assert %{"error" => "enrollment_rate_limited"} =
             context.user |> proof() |> enroll(context.fingerprint) |> json_response(429)
  end

  test "only an issued credential invalidates previews, and only in rooms with active runs", context do
    instance = Fixtures.enroll(context.user, machine_fingerprint: context.fingerprint)
    active = World.new(user: context.user, instance: instance)
    World.run!(active)
    ended = World.new(user: context.user, instance: instance)
    {:ok, _} = World.settle(World.run!(ended))

    for world <- [active, ended], do: :ok = Notify.subscribe(world.room_id)
    active_topic = "workroom:events:" <> active.room_id
    ended_topic = "workroom:events:" <> ended.room_id

    proof = proof(context.user)
    assert proof |> enroll(context.fingerprint) |> json_response(201)
    assert_received %Broadcast{event: "preview_invalidate", topic: ^active_topic}
    refute_received %Broadcast{event: "preview_invalidate", topic: ^ended_topic}

    assert proof |> enroll(context.fingerprint) |> json_response(200)
    refute_received %Broadcast{event: "preview_invalidate"}
  end
end
