defmodule SymmetryControl.Archive.IngestAttributionTest do
  use SymmetryControl.DataCase

  alias SymmetryControl.Archive.Ingest
  alias SymmetryControl.ArchiveWorld
  alias SymmetryControl.Fixtures.Archive

  setup do: {:ok, world: ArchiveWorld.new()}

  test "attribution comes from the credential and server records", %{world: world} do
    turn = Archive.turn(1, "hello", %{"files_touched" => ["lib/a.ex", "lib/a.ex", "lib/b.ex"]})
    %{id: id, turn_ids: [turn_id]} = ArchiveWorld.session!(world, [turn])

    assert %{
             user_id: user_id,
             instance_id: instance_id,
             project_id: project_id,
             repository_id: repository_id,
             origin_kind: "human"
           } = row!("collected_sessions", id: id)

    assert {user_id, instance_id, project_id, repository_id} ==
             {world.user.id, world.instance.id, world.project_id, world.repository_id}

    stored = row!("collected_turns", id: turn_id)
    assert stored.content_sha256 == :crypto.hash(:sha256, "hello")
    assert stored.files_touched == ["lib/a.ex", "lib/b.ex"]
    assert stored.files_touched_text =~ "lib/a.ex"
    assert stored.files_touched_text =~ "lib/b.ex"
  end

  test "an automation instance's sessions are of automation origin" do
    world = ArchiveWorld.new(instance_kind: "automation")
    %{id: id} = ArchiveWorld.session!(world, ["x"])
    assert row!("collected_sessions", id: id).origin_kind == "automation"
  end

  test "identity claims that the server cannot confirm are rejected", %{world: world} do
    other_project_run = World.run!(World.new())
    other_instance_run = [project_id: world.project_id] |> World.new() |> World.run!()
    [_, repo_name] = String.split(world.repository, "/")

    body = ArchiveWorld.body(world, ["x"])
    session = fn attrs -> update_in(body["sessions"], fn [s] -> [Map.merge(s, attrs)] end) end
    managed = fn run -> session.(%{"origin" => "symmetry_run", "run_id" => run.run_id}) end

    cases = [
      {"foreign wire instance", %{body | "instance_id" => Ecto.UUID.generate()}, :instance_mismatch},
      {"missing slug", update_in(body["sessions"], fn [s] -> [Map.delete(s, "repository_slug")] end),
       :project_unresolved},
      {"suffix-only slug", session.(%{"repository_slug" => repo_name}), :project_unresolved},
      {"unenrolled slug", session.(%{"repository_slug" => "acme/unknown"}), :project_unresolved},
      {"run of another project", managed.(other_project_run), :run_project_mismatch},
      {"run of another instance", managed.(other_instance_run), :run_project_mismatch}
    ]

    for {name, request, reason} <- cases do
      assert Archive.ingest(world.instance, request) == {:error, reason}, name
    end

    assert count("collected_sessions") == 0
  end

  test "a session never moves to another project or repository", %{world: world} do
    %{id: id, body: body} = ArchiveWorld.session!(world, ["x"])
    sibling = row!("repositories", id: Fixtures.repository(world.project_id)).full_name
    elsewhere = ArchiveWorld.new(user: world.user).repository

    for slug <- [sibling, elsewhere] do
      moved =
        body["sessions"]
        |> update_in(fn [s] -> [%{s | "repository_slug" => slug}] end)
        |> Map.put("batch_id", Ecto.UUID.generate())

      assert Ingest.ingest(world.instance.credential, moved) == {:error, :project_mismatch}
    end

    assert %{project_id: project_id, repository_id: repository_id} =
             row!("collected_sessions", id: id)

    assert {project_id, repository_id} == {world.project_id, world.repository_id}
  end

  test "optional turn fields are persisted, and content may be empty", %{world: world} do
    attrs = %{
      "parent_entry_id" => "parent-1",
      "model" => "model-x",
      "tool_name" => "Bash",
      "structured_payload" => %{"exit" => 0},
      "content_truncated" => true,
      "omitted_bytes" => 42
    }

    %{turn_ids: [turn_id]} = ArchiveWorld.session!(world, [Archive.turn(1, "", attrs)])

    stored = row!("collected_turns", id: turn_id)
    assert stored.content_text == ""

    for {key, value} <- attrs do
      assert Map.fetch!(stored, String.to_existing_atom(key)) == value, key
    end
  end

  describe "session outcome" do
    test "an ad-hoc session takes the body outcome and never downgrades a terminal one",
         %{world: world} do
      native = %{"native_session_id" => "adhoc"}
      %{id: id} = ArchiveWorld.session!(world, ["a"], Map.put(native, "outcome", "failed"))
      assert row!("collected_sessions", id: id).outcome == "failed"

      ArchiveWorld.session!(world, ["a"], Map.put(native, "outcome", "active"))
      assert row!("collected_sessions", id: id).outcome == "failed"
    end

    test "a managed run's state is authoritative over the body" do
      execution = World.new()
      repository = row!("repositories", id: Fixtures.repository(execution.project_id)).full_name
      world = %{instance: execution.instance, repository: repository}
      run = World.run!(execution)

      managed = fn native ->
        %{
          "native_session_id" => native,
          "origin" => "symmetry_run",
          "run_id" => run.run_id,
          "outcome" => "succeeded"
        }
      end

      %{id: live} = ArchiveWorld.session!(world, ["a"], managed.("live"))
      assert row!("collected_sessions", id: live).outcome == nil

      {:ok, _} = World.settle(run, "failed")
      %{id: ended} = ArchiveWorld.session!(world, ["a"], managed.("ended"))
      assert row!("collected_sessions", id: ended).outcome == "failed"
    end
  end
end
