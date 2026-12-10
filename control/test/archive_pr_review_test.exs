defmodule SymmetryControl.ArchivePrReviewTest do
  @moduledoc """
  Live PG 18.6 regression tests for pull-request review findings on Goal 0014:

  - Memory note `edit`/`supersede` decode their buffered body through
    `SymmetryControlWeb.ContractRequest.decode_map/1`, so duplicate JSON members and
    bare integers outside `-(2^53 - 1)..(2^53 - 1)` are rejected with
    `400 malformed_wire_json` before any revision, disposition, or note state mutates.
  """

  use SymmetryControl.ConnCase, async: false

  import Ecto.Query
  import SymmetryControl.ArchiveFixtures

  alias SymmetryControl.Accounts
  alias SymmetryControl.Archive.MemoryNote
  alias SymmetryControl.Archive.MemoryRevision
  alias SymmetryControl.Repo

  setup do
    user = SymmetryControl.AuthFixtures.user()
    {instance, _instance_token} = SymmetryControl.AuthFixtures.instance(user)
    {_session, session_token} = SymmetryControl.AuthFixtures.session_token(user)
    team = Accounts.ensure_team!()
    project = project(team)

    note_id = Ecto.UUID.generate()
    revision_id = Ecto.UUID.generate()
    now = DateTime.truncate(DateTime.utc_now(), :microsecond)

    Repo.insert_all(MemoryNote, [
      %{
        id: note_id,
        project_id: project.id,
        slug: "pr-review-#{System.unique_integer([:positive])}",
        category: "repo_gotcha",
        state: "active",
        lock_version: 1,
        inserted_at: now,
        updated_at: now
      }
    ])

    Repo.insert_all(MemoryRevision, [
      %{
        id: revision_id,
        note_id: note_id,
        project_id: project.id,
        revision: 1,
        title: "original",
        summary_line: "original summary",
        body_markdown: "original body",
        authored_by_kind: "human",
        authored_by_user_id: user.id,
        human_verified: true,
        is_quarantined: false,
        disposition: "approved",
        inserted_at: now
      }
    ])

    Repo.update_all(from(n in MemoryNote, where: n.id == ^note_id), set: [current_revision_id: revision_id])

    %{
      user: user,
      instance: instance,
      session_token: session_token,
      project: project,
      note_id: note_id,
      revision_id: revision_id
    }
  end

  test "duplicate members and unsafe integers never reach memory note mutation", ctx do
    assert note_unchanged(ctx)

    for path <- ["edit", "supersede"] do
      duplicate = ~s({"body_markdown":"a","body_markdown":"b","by_note_id":"#{Ecto.UUID.generate()}"})
      assert {path, 400, "malformed_wire_json"} == rejected(ctx, path, duplicate)
    end

    for path <- ["edit", "supersede"] do
      assert {path, 400, "malformed_wire_json"} == rejected(ctx, path, ~s({"body_markdown":9007199254740992}))
    end

    assert note_unchanged(ctx)
  end

  test "a scanned body still edits the note", ctx do
    conn =
      note_post(
        ctx,
        "edit",
        ~s({"body_markdown":"reviewed body","title":"reviewed","expected_lock_version":1,"base_revision_id":"#{ctx.revision_id}"})
      )

    assert conn.status == 200
    assert Repo.aggregate(from(r in MemoryRevision, where: r.note_id == ^ctx.note_id), :count) == 2

    edited =
      Repo.one!(
        from(r in MemoryRevision,
          where: r.note_id == ^ctx.note_id and r.revision == 2,
          select: {r.body_markdown, r.title}
        )
      )

    assert edited == {"reviewed body", "reviewed"}
  end

  defp rejected(ctx, path, raw) do
    conn = note_post(ctx, path, raw)

    {path, conn.status, json_body(conn)["error"]}
  end

  defp note_post(ctx, path, raw) do
    build_conn()
    |> put_req_header("authorization", "Bearer " <> ctx.session_token)
    |> put_req_header("origin", SymmetryControl.Settings.public_origin())
    |> put_req_header("x-symmetry-csrf", SymmetryControl.Accounts.Token.csrf_token(ctx.session_token))
    |> raw_post("/api/v2/archive/memory-notes/#{ctx.note_id}/#{path}", raw)
  end

  defp note_unchanged(ctx) do
    note = Repo.get!(MemoryNote, ctx.note_id)

    note.current_revision_id == ctx.revision_id and
      Repo.get!(MemoryRevision, ctx.revision_id).body_markdown == "original body" and
      Repo.aggregate(from(r in MemoryRevision, where: r.note_id == ^ctx.note_id), :count) == 1
  end
end
