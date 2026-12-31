defmodule SymmetryControl.Archive.ArchiveHttpTest do
  use SymmetryControlWeb.ConnCase

  alias SymmetryControl.ArchiveWorld

  setup do
    world = ArchiveWorld.new()
    {:ok, world: world, token: ArchiveWorld.member(world).raw_token}
  end

  defp post_as(token, path, body), do: token |> as() |> json_post(path, body)

  defp memory_path(note_id, action), do: "/api/v2/archive/memory-notes/#{note_id}/#{action}"

  defp revision_path(id, action), do: "/api/v2/archive/memory-revisions/#{id}/#{action}"

  test "quarantine needs the CSRF header in addition to the session", ctx do
    %{turn_ids: [turn_id]} = ArchiveWorld.session!(ctx.world, ["secret"])
    body = %{"schema_version" => "symmetry.v2.archive_quarantine_request", "turn_ids" => [turn_id]}
    path = "/api/v2/archive/quarantine"

    assert api_conn() |> bearer(ctx.token) |> json_post(path, body) |> json_response(403)
    refute row!("collected_turns", id: turn_id).is_quarantined

    assert %{"quarantined_turns" => 1} = ctx.token |> post_as(path, body) |> json_response(200)
  end

  test "memory bodies with duplicate members or unsafe integers change nothing", ctx do
    %{note_id: note_id, revision_id: base} = ArchiveWorld.note!(ctx.world)
    %{note_id: replacement} = ArchiveWorld.note!(ctx.world)
    valid = %{"title" => "T", "base_revision_id" => base, "expected_lock_version" => 1}

    bodies = [
      {"edit", ~s({"title":"a","title":"b","base_revision_id":"#{base}","expected_lock_version":1})},
      {"edit", ~s({"title":"a","base_revision_id":"#{base}","expected_lock_version":9007199254740993})},
      {"supersede", ~s({"by_note_id":"#{replacement}","by_note_id":"#{replacement}","expected_lock_version":1})},
      {"edit", Jason.encode!(%{valid | "title" => %{"nested" => true}})}
    ]

    for {action, body} <- bodies do
      assert %{"error" => "malformed_wire_json"} =
               ctx.token |> post_as(memory_path(note_id, action), body) |> json_response(400),
             body
    end

    assert %{lock_version: 1, state: "active"} = row!("memory_notes", id: note_id)
    assert %{"revision" => 2} = ctx.token |> post_as(memory_path(note_id, "edit"), valid) |> json_response(200)
  end

  test "memory mutations require compare-and-swap fields and refuse stale ones", ctx do
    %{note_id: note_id, revision_id: revision_id} =
      ArchiveWorld.note!(ctx.world, disposition: "approved")

    edit = memory_path(note_id, "edit")
    reject = revision_path(revision_id, "reject")
    pin = "/portal/api/archive/memory-notes/#{note_id}/pin"
    cas = %{"expected_lock_version" => 1, "expected_disposition" => "approved"}

    cases = [
      {edit, %{"title" => "T"}, 422, "invalid_version"},
      {edit, %{"title" => "T", "expected_lock_version" => 1}, 409, "version_conflict"},
      {edit, %{"title" => "T", "expected_lock_version" => 1, "base_revision_id" => Ecto.UUID.generate()}, 409,
       "version_conflict"},
      {reject, %{}, 422, "invalid_version"},
      {reject, %{"expected_lock_version" => 1}, 422, "invalid_request"},
      {reject, %{cas | "expected_lock_version" => 0}, 409, "version_conflict"},
      {reject, %{cas | "expected_disposition" => "proposed"}, 409, "disposition_conflict"},
      {pin, %{"pinned" => true}, 422, "invalid_version"},
      {pin, %{"pinned" => true, "expected_lock_version" => 2}, 409, "version_conflict"}
    ]

    for {path, body, status, error} <- cases do
      conn = post_as(ctx.token, path, body)
      assert {conn.status, Jason.decode!(conn.resp_body)["error"]} == {status, error}, inspect({path, body})
    end

    assert row!("memory_revisions", id: revision_id).disposition == "approved"
    assert ctx.token |> post_as(pin, %{"pinned" => true, "expected_lock_version" => 1}) |> json_response(200)
    assert row!("memory_notes", id: note_id).pinned_by_user_id == ctx.world.user.id
  end
end
