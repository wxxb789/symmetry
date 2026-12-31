defmodule SymmetryControl.Portal.ArchiveTest do
  use SymmetryControl.DataCase

  alias SymmetryControl.Archive.MemoryNote
  alias SymmetryControl.Archive.MemoryRevision
  alias SymmetryControl.Fixtures.Archive, as: Ingested
  alias SymmetryControl.Portal.Archive

  setup do
    user = Fixtures.user()
    project_id = Fixtures.project()
    repository = row!("repositories", id: Fixtures.repository(project_id))
    %{user: user, credential: Fixtures.sign_in(user), project_id: project_id, repository: repository.full_name}
  end

  test "session turns honour the incarnation and around_turn window and reject bad integers", ctx do
    instance = Fixtures.enroll(ctx.user)
    turns = Enum.map([1, 50, 130, 135], &Ingested.turn(&1, "current #{&1}", %{"incarnation_seq" => 2}))
    first = Ingested.turn(1, "original")
    body = Ingested.body(instance, ctx.repository, [%{"turns" => [first]}])
    Ingested.ingest!(instance, body)
    [%{"native_session_id" => native}] = body["sessions"]

    Ingested.ingest!(
      instance,
      Ingested.body(instance, ctx.repository, [%{"native_session_id" => native, "turns" => turns}])
    )

    session_id = row!("collected_sessions", native_session_id: native).id
    fetch = &Archive.session_turns(ctx.credential, session_id, &1)

    {:ok, around} = fetch.(%{"incarnation" => "2", "around_turn" => "135"})
    assert %{"user_id" => user_id, "incarnation_seq" => 2} = around["session"]
    assert user_id == ctx.user.id
    assert Enum.map(around["turns"], & &1["turn_seq"]) == [130, 135]
    assert around["has_older"]

    {:ok, original} = fetch.(%{"incarnation" => "1"})
    assert [%{"content_text" => "original"}] = original["turns"]

    assert fetch.(%{"incarnation" => "999999999999"}) == {:error, :invalid_param}
    assert {:error, :invalid_param} = Archive.list_sessions(ctx.credential, %{"author" => "not-a-uuid"})
  end

  test "search scope selects sessions, turns or both and rejects anything else", ctx do
    instance = Fixtures.enroll(ctx.user)
    session = %{"title" => "zebra session", "turns" => [Ingested.turn(1, "zebra turn")]}
    Ingested.ingest!(instance, Ingested.body(instance, ctx.repository, [session]))

    search = &Archive.list_sessions(ctx.credential, %{"query" => "zebra", "scope" => &1})

    assert {:ok, %{"sessions" => [_], "turn_hits" => [_]}} = search.("both")
    assert {:ok, %{"sessions" => [_], "turn_hits" => []}} = search.("sessions")
    assert {:ok, %{"sessions" => [], "turn_hits" => [_]}} = search.("turns")
    assert search.("invalid") == {:error, :invalid_param}
  end

  test "the note list carries counts and pending proposals; history is read page by page", ctx do
    note = %MemoryNote{
      id: Ecto.UUID.generate(),
      project_id: ctx.project_id,
      slug: "note",
      category: "repo_gotcha",
      state: "active"
    }

    Repo.insert!(note)

    revisions =
      for {number, disposition} <- [{1, "approved"}, {2, "proposed"}] do
        Repo.insert!(%MemoryRevision{
          id: Ecto.UUID.generate(),
          note_id: note.id,
          project_id: ctx.project_id,
          revision: number,
          title: "v#{number}",
          summary_line: "summary",
          body_markdown: "body",
          authored_by_kind: "human",
          disposition: disposition
        })
      end

    update!("memory_notes", [id: note.id], current_revision_id: hd(revisions).id)

    assert {:ok, %{"notes" => [listed]}} = Archive.list_memory_notes(ctx.credential, %{"project_id" => ctx.project_id})
    assert listed["revision_count"] == 2
    assert listed["revisions"] == []
    assert [%{"revision" => 2}] = listed["pending_proposals"]

    page = &Archive.list_memory_note_revisions(ctx.credential, note.id, Map.put(&1, "limit", "1"))

    assert {:ok, %{"revisions" => [%{"revision" => 2}], "has_more" => true, "next_cursor" => cursor}} = page.(%{})
    assert {:ok, %{"revisions" => [%{"revision" => 1}], "has_more" => false}} = page.(%{"cursor" => cursor})
  end
end
