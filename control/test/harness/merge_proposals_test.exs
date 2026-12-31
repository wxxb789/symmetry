defmodule SymmetryControlWeb.HarnessMergeProposalsTest do
  use SymmetryControlWeb.ConnCase

  alias SymmetryControl.Harness
  alias SymmetryControl.HarnessArtifacts

  setup do
    user = Fixtures.user()
    %{user: user, session: Fixtures.sign_in(user), instance: Fixtures.enroll(user)}
  end

  defp proposal(overrides \\ %{}) do
    draft =
      Map.merge(
        %{
          "schema_version" => "symmetry.v2.harness_merge_proposal",
          "proposal_id" => "proposal-1",
          "artifact_id" => "rule-a",
          "target_path" => "/home/dev/.codex/config.toml",
          "bundle_revision_id" => Ecto.UUID.generate(),
          "manifest_sha256" => String.duplicate("b", 64),
          "content_sha256" => String.duplicate("c", 64),
          "base_content_sha256" => String.duplicate("d", 64),
          "unified_diff" => "--- a\n+++ b\n",
          "managed_keys" => ["model"],
          "managed_patch" => ~s({"set":{"model":"team"}})
        },
        overrides
      )

    fields = ~w(artifact_id target_path content_sha256 base_content_sha256 unified_diff managed_patch)
    Map.put(draft, "preview_sha256", HarnessArtifacts.proposal_preview_sha256(Enum.map(fields, &draft[&1])))
  end

  defp submit(instance, body), do: Harness.submit_proposal(instance.id, body, instance.credential)

  defp consent(ctx, instance, sha) do
    Harness.consent(
      "proposal-1",
      %{"consent" => true, "instance_id" => instance.id, "proposal_sha256" => sha},
      ctx.session
    )
  end

  defp status(instance, sha, opts \\ []),
    do: Harness.proposal_status(instance.id, "proposal-1", instance.credential, sha, opts)

  defp admit(instance, sha, attempt), do: status(instance, sha, admit: true, attempt_id: attempt)

  defp release(instance, sha, attempt),
    do: Harness.release_apply_admission(instance.id, "proposal-1", instance.credential, sha, attempt)

  defp applied(instance, sha, attempt),
    do: Harness.mark_applied(instance.id, "proposal-1", instance.credential, sha, attempt)

  defp state!(instance), do: row!("harness_merge_proposals", instance_id: instance.id).state

  defp consented!(ctx) do
    body = proposal()
    {:ok, %{"state" => "pending"}} = submit(ctx.instance, body)
    {:ok, %{"state" => "consented"}} = consent(ctx, ctx.instance, body["preview_sha256"])
    body["preview_sha256"]
  end

  defp url(instance, suffix), do: "/api/v2/instances/#{instance.id}/harness/merge-proposals" <> suffix

  test "a proposal stays pending until consent to the current preview, which replays", %{instance: instance} = ctx do
    body = proposal()
    submitted = instance.token |> as() |> json_post(url(instance, ""), body) |> json_response(201)
    assert submitted["state"] == "pending"

    consent = %{
      "schema_version" => "symmetry.v2.harness_proposal_consent",
      "consent" => true,
      "instance_id" => instance.id,
      "proposal_sha256" => body["preview_sha256"]
    }

    post = fn overrides ->
      ctx.session.raw_token
      |> as()
      |> json_post("/api/v2/harness/merge-proposals/proposal-1/consent", Map.merge(consent, overrides))
    end

    assert %{"error" => "merge_proposal_preview_mismatch"} =
             %{"proposal_sha256" => String.duplicate("0", 64)} |> post.() |> json_response(422)

    # Declining is not a domain transition: the contract has no such body.
    assert %{"context" => %{"class" => "schema_invalid"}} = %{"consent" => false} |> post.() |> json_response(400)
    assert state!(instance) == "pending"

    for _replay <- 1..2, do: assert(%{"state" => "consented"} = %{} |> post.() |> json_response(200))
  end

  test "resubmitting a changed preview voids the earlier consent", %{instance: instance} = ctx do
    old_sha = consented!(ctx)
    changed = proposal(%{"unified_diff" => "--- a\n+++ b\n+changed\n"})

    assert {:ok, %{"state" => "pending"}} = submit(instance, changed)
    assert {:error, :proposal_preview_mismatch} = consent(ctx, instance, old_sha)
    assert state!(instance) == "pending"
    assert {:ok, %{"state" => "consented"}} = consent(ctx, instance, changed["preview_sha256"])
  end

  test "the same proposal id on two instances is consented and tracked independently", %{instance: first} = ctx do
    second = Fixtures.enroll(ctx.user)
    body = proposal()
    for instance <- [first, second], do: {:ok, _} = submit(instance, body)

    assert {:ok, %{"state" => "consented"}} = consent(ctx, second, body["preview_sha256"])
    assert {state!(first), state!(second)} == {"pending", "consented"}
  end

  test "status, admit, release and applied require the exact proposal_sha256", %{instance: instance} = ctx do
    sha = consented!(ctx)
    wrong = String.duplicate("0", 64)

    for query <- ["", "?proposal_sha256=#{wrong}", "?preview_sha256=#{sha}"],
        {method, suffix, extra} <- [
          {:get, "/proposal-1", ""},
          {:get, "/proposal-1", "admit=true&attempt_id=a"},
          {:post, "/proposal-1/applied", "attempt_id=a"},
          {:post, "/proposal-1/release-admission", "attempt_id=a"}
        ] do
      separator = if query == "", do: "?", else: "&"
      path = url(instance, suffix) <> query <> separator <> extra
      conn = as(instance.token)
      response = if method == :get, do: get(conn, path), else: json_post(conn, path, "")

      assert %{"error" => "merge_proposal_preview_mismatch"} = json_response(response, 422), path
    end

    # A plain status read never admits.
    assert %{"state" => "consented"} =
             instance.token |> as() |> get(url(instance, "/proposal-1?proposal_sha256=#{sha}")) |> json_response(200)

    assert row!("harness_merge_proposals", instance_id: instance.id).apply_attempt_id == nil

    missing_attempt = url(instance, "/proposal-1?proposal_sha256=#{sha}&admit=true")

    assert %{"error" => "merge_proposal_apply_attempt_required"} =
             instance.token |> as() |> get(missing_attempt) |> json_response(422)
  end

  test "one attempt owns the apply admission until it releases or applies", %{instance: instance} = ctx do
    sha = consented!(ctx)

    assert {:error, :proposal_apply_not_admitted} = applied(instance, sha, "one")

    for _replay <- 1..2, do: assert({:ok, %{"state" => "consented"}} = admit(instance, sha, "one"))

    competing = [
      admit: fn -> admit(instance, sha, "two") end,
      release: fn -> release(instance, sha, "two") end,
      applied: fn -> applied(instance, sha, "two") end,
      resubmit: fn -> submit(instance, proposal(%{"unified_diff" => "changed"})) end
    ]

    for {name, call} <- competing, do: assert(call.() == {:error, :proposal_apply_in_flight}, inspect(name))

    assert {:ok, %{"state" => "consented"}} = release(instance, sha, "one")
    assert {:ok, %{"state" => "consented"}} = admit(instance, sha, "two")
    assert {:ok, %{"state" => "applied", "preview_sha256" => ^sha}} = applied(instance, sha, "two")
    assert {:ok, %{"state" => "applied"}} = status(instance, sha)
  end

  test "an in-flight admission is a catalogued 409 on the wire", %{instance: instance} = ctx do
    sha = consented!(ctx)
    {:ok, _} = admit(instance, sha, "one")
    path = url(instance, "/proposal-1/applied?proposal_sha256=#{sha}&attempt_id=two")

    assert %{"error" => "merge_proposal_apply_in_flight"} =
             instance.token |> as() |> json_post(path, "") |> json_response(409)
  end
end
