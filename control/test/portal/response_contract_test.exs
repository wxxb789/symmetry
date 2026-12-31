defmodule SymmetryControlWeb.PortalResponseContractTest do
  @moduledoc """
  Walks every portal response over populated data. `Protocol.json/3` raises in test
  builds when a payload leaves its manifest schema, so reaching the status is the
  assertion.
  """

  use SymmetryControlWeb.ConnCase

  alias SymmetryControl.Archive.MemoryNote
  alias SymmetryControl.Archive.MemoryRevision
  alias SymmetryControl.Fixtures.Archive, as: Ingested

  test "every portal read and mutation receipt matches its schema" do
    world = World.new()
    World.run!(world)
    # Populate the inbox and fleet so their item shapes are checked, not just empty lists.
    World.request!(world, agent: "claude_code")
    Fixtures.bundle_revision()
    insert!("instance_harness_status", %{instance_id: world.instance.id, reported_at: DateTime.utc_now()})
    teammate = Fixtures.user()
    repository = row!("repositories", id: Fixtures.repository(world.project_id)).full_name
    session = %{"title" => "contract session", "turns" => [Ingested.turn(1, "contract turn")]}
    Ingested.ingest!(world.instance, Ingested.body(world.instance, repository, [session]))
    session_id = row!("collected_sessions", instance_id: world.instance.id).id

    note_id = Ecto.UUID.generate()

    Repo.insert!(%MemoryNote{
      id: note_id,
      project_id: world.project_id,
      slug: "contract",
      category: "repo_gotcha",
      state: "active"
    })

    Repo.insert!(%MemoryRevision{
      id: Ecto.UUID.generate(),
      note_id: note_id,
      project_id: world.project_id,
      revision: 1,
      title: "t",
      summary_line: "s",
      body_markdown: "b",
      authored_by_kind: "human",
      disposition: "proposed"
    })

    user = fn -> as(world.session.raw_token) end

    for path <- [
          "/board",
          "/workrooms/#{world.room_id}/overview",
          "/inbox",
          "/fleet",
          "/archive/sessions",
          "/archive/sessions?query=contract",
          "/archive/sessions/#{session_id}/turns",
          "/archive/sessions/#{session_id}/turns?after_turn=99",
          "/archive/memory-notes",
          "/archive/memory-notes/#{note_id}/revisions"
        ] do
      assert json_response(get(user.(), "/portal/api" <> path), 200), path
    end

    created =
      user.() |> json_post("/portal/api/tasks", %{title: "Contract", project_id: world.project_id}) |> json_response(201)

    state = %{state: "in_progress", expected_lock_version: 1}
    assert user.() |> json_put("/portal/api/tasks/#{created["id"]}/state", state) |> json_response(200)

    invite = %{target_user_id: teammate.id, note: "look"}
    assert user.() |> json_post("/portal/api/workrooms/#{world.room_id}/relay-invite", invite) |> json_response(200)

    pin = "/portal/api/archive/memory-notes/#{note_id}/pin"
    assert json_response(json_post(user.(), pin, %{pinned: true}), 422)["error"] == "invalid_version"
    version = row!("memory_notes", id: note_id).lock_version
    assert user.() |> json_post(pin, %{pinned: true, expected_lock_version: version}) |> json_response(200)
  end
end
