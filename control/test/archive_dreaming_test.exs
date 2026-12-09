defmodule SymmetryControl.ArchiveDreamingTest do
  use SymmetryControl.DataCase, async: false

  import Ecto.Query
  import SymmetryControl.ArchiveFixtures

  alias SymmetryControl.Archive.CollectedSession
  alias SymmetryControl.Archive.CollectedTurn
  alias SymmetryControl.Archive.DreamAttemptInput
  alias SymmetryControl.Archive.DreamBatchClaim
  alias SymmetryControl.Archive.DreamClaimAttempt
  alias SymmetryControl.Archive.Dreaming
  alias SymmetryControl.Archive.Dreaming.Commit
  alias SymmetryControl.Archive.Dreaming.Lifecycle
  alias SymmetryControl.Archive.MemoryCitation
  alias SymmetryControl.Archive.MemoryNote
  alias SymmetryControl.Archive.MemoryRevision
  alias SymmetryControl.Archive.MemoryRevisionInput
  alias SymmetryControl.Archive.Quarantine
  alias SymmetryControl.Archive.UUID
  alias SymmetryControl.Repo

  setup do
    previous = Application.get_env(:symmetry_control, :dreaming)

    Application.put_env(
      :symmetry_control,
      :dreaming,
      Keyword.merge(previous || [],
        min_sessions: 1,
        max_sessions: 40,
        daily_budget_microusd: 10_000_000,
        attempt_budget_microusd: 100_000,
        lease_seconds: 120,
        max_input_bytes: 192 * 1024
      )
    )

    on_exit(fn ->
      if previous,
        do: Application.put_env(:symmetry_control, :dreaming, previous),
        else: Application.delete_env(:symmetry_control, :dreaming)
    end)

    user = SymmetryControl.AuthFixtures.user()
    {instance, token} = SymmetryControl.AuthFixtures.instance(user)
    team = SymmetryControl.Accounts.ensure_team!()
    project = project(team)
    repository = repository(project, "org/dream-#{System.unique_integer([:positive])}")
    {:ok, credential} = SymmetryControl.Accounts.authenticate_instance(token)

    %{
      user: user,
      instance: instance,
      token: token,
      team: team,
      project: project,
      repository: repository,
      credential: credential
    }
  end

  test "claim freezes inputs, records a reservation, and rejects a concurrent claim", ctx do
    seed_session(ctx, "claim-session", ["alpha content", "beta content"])

    assert {:ok, claim} = Dreaming.claim(ctx.project.id, owner: "worker-a")
    assert length(claim.turns) == 2
    expected_reserved = max(100_000, Dreaming.worst_case_attempt_microusd(byte_size(Jason.encode!(claim.prompt)), 8_000))
    assert claim.reserved_budget_microusd == expected_reserved

    attempt = Repo.get!(DreamClaimAttempt, claim.attempt_id)
    assert attempt.reserved_budget_microusd == expected_reserved
    assert attempt.finished_at == nil

    inputs = Repo.all(from(i in DreamAttemptInput, where: i.claim_attempt_id == ^claim.attempt_id))
    assert length(inputs) == 2
    assert Enum.all?(inputs, &(&1.input_kind == "gathered"))
  end

  test "lease takeover mints a new attempt without mutating the prior attempt", ctx do
    seed_session(ctx, "takeover-session", ["content one"])

    assert {:ok, first} = Dreaming.claim(ctx.project.id, owner: "worker-a")

    Repo.update_all(from(c in DreamBatchClaim, where: c.id == ^first.claim_id),
      set: [lease_expires_at: DateTime.shift(DateTime.utc_now(), minute: -1)]
    )

    assert {:ok, second} = Dreaming.claim(ctx.project.id, owner: "worker-b")
    assert second.attempt_id != first.attempt_id

    prior = Repo.get!(DreamClaimAttempt, first.attempt_id)
    assert prior.finished_at == nil
    assert prior.reserved_budget_microusd == first.reserved_budget_microusd

    current = Repo.get!(DreamBatchClaim, first.claim_id)
    assert current.claim_owner == "worker-b"
    assert current.claim_attempt_id == second.attempt_id
    assert current.retry_count == 1

    prior_inputs = Repo.all(from(i in DreamAttemptInput, where: i.claim_attempt_id == ^first.attempt_id))
    assert length(prior_inputs) == 1
  end

  test "commit publishes revisions with validated citations and marks gathered turns", ctx do
    seed_session(ctx, "commit-session", ["the archive is append-only"])

    {:ok, claim} = Dreaming.claim(ctx.project.id, owner: "worker-a")
    proposal = proposal(claim, "archive-append-only", "the archive is append-only")

    assert {:ok, result} = Commit.commit(claim.claim_id, claim.attempt_id, "worker-a", proposal)
    assert [note] = result["notes"]
    assert note["state"] == "active"

    revision = Repo.get!(MemoryRevision, note["revision_id"])
    assert revision.title == "Archive invariant"
    assert revision.authored_by_kind == "dream_worker"

    citations = Repo.all(from(c in MemoryCitation, where: c.revision_id == ^revision.id))
    assert [citation] = citations
    assert citation.excerpt == "the archive is append-only"
    assert citation.session_id == hd(claim.turns)["session_id"]

    input_count =
      Repo.aggregate(from(i in MemoryRevisionInput, where: i.revision_id == ^revision.id), :count)

    assert input_count == 1

    committed = Repo.all(from(t in CollectedTurn, where: not is_nil(t.dream_committed_at)))
    assert length(committed) == 1
    assert Repo.get!(DreamBatchClaim, claim.claim_id).state == "succeeded"
    assert Repo.get!(DreamClaimAttempt, claim.attempt_id).finished_at
  end

  test "zero-citation proposals are rejected and the claim remains fenced", ctx do
    seed_session(ctx, "zero-citation", ["citation needed"])

    {:ok, claim} = Dreaming.claim(ctx.project.id, owner: "worker-a")
    proposal = proposal(claim, "no-citations", nil)

    assert {:error, :zero_citation} = Commit.commit(claim.claim_id, claim.attempt_id, "worker-a", proposal)
    assert Repo.get!(DreamBatchClaim, claim.claim_id).state == "claimed"
    assert Repo.aggregate(MemoryRevision, :count) == 0
  end

  test "citation excerpts must be verbatim substrings of a frozen input", ctx do
    seed_session(ctx, "verbatim", ["exact wording here"])

    {:ok, claim} = Dreaming.claim(ctx.project.id, owner: "worker-a")
    proposal = proposal(claim, "bad-excerpt", "different wording")

    assert {:error, :invalid_citation} = Commit.commit(claim.claim_id, claim.attempt_id, "worker-a", proposal)
  end

  test "a stale owner or attempt cannot commit", ctx do
    seed_session(ctx, "stale", ["content"])

    {:ok, claim} = Dreaming.claim(ctx.project.id, owner: "worker-a")
    proposal = proposal(claim, "stale-note", "content")

    assert {:error, :stale_claim} = Commit.commit(claim.claim_id, claim.attempt_id, "worker-b", proposal)
    assert {:error, :stale_claim} = Commit.commit(claim.claim_id, Ecto.UUID.generate(), "worker-a", proposal)
  end

  test "human-verified notes route Dream output to proposed_conflict", ctx do
    seed_session(ctx, "conflict", ["human curated fact"])

    note_id = insert_human_note(ctx, "human-note")

    {:ok, claim} = Dreaming.claim(ctx.project.id, owner: "worker-a")
    proposal = proposal(claim, "human-note", "human curated fact")

    assert {:ok, result} = Commit.commit(claim.claim_id, claim.attempt_id, "worker-a", proposal)
    assert [note] = result["notes"]
    assert note["state"] == "proposed_conflict"

    stored = Repo.get!(MemoryNote, note_id)
    assert stored.state == "proposed_conflict"
    human_revision = Repo.get!(MemoryRevision, stored.current_revision_id)
    assert human_revision.authored_by_kind == "human"
    assert human_revision.human_verified
  end

  test "late-committed lower turn_seq remains eligible for the next dream run", ctx do
    response =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{"native_session_id" => "late-turn", "turns" => [turn(1, "one"), turn(3, "three")]}
        ])
      )

    [session] = response["sessions"]
    mark_terminal!(session["session_id"])

    {:ok, claim} = Dreaming.claim(ctx.project.id, owner: "worker-a")
    proposal = proposal(claim, "late-turn-note", "one")
    assert {:ok, _} = Commit.commit(claim.claim_id, claim.attempt_id, "worker-a", proposal)

    ingest!(
      ctx.token,
      body(ctx.instance, ctx.repository, [
        %{"native_session_id" => "late-turn", "turns" => [turn(2, "two")]}
      ])
    )

    assert {:ok, next_claim} = Dreaming.claim(ctx.project.id, owner: "worker-b")
    assert [only] = next_claim.turns
    assert only["turn_seq"] == 2
  end

  test "imported seed turns never satisfy Dreaming evidence", ctx do
    response =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{"native_session_id" => "seed-only", "turns" => [turn(1, "imported only", %{"is_imported_seed" => true})]}
        ])
      )

    [session] = response["sessions"]
    mark_terminal!(session["session_id"])

    assert {:error, :insufficient_evidence} = Dreaming.claim(ctx.project.id, owner: "worker-a")
  end

  test "claim requires the minimum eligible session count", ctx do
    Application.put_env(
      :symmetry_control,
      :dreaming,
      Keyword.put(Application.get_env(:symmetry_control, :dreaming), :min_sessions, 8)
    )

    seed_session(ctx, "only-one", ["lonely"])

    assert {:error, :insufficient_evidence} = Dreaming.claim(ctx.project.id, owner: "worker-a")
  end

  test "claim enforces the daily spend reservation", ctx do
    seed_session(ctx, "budget", ["spendy"])

    Application.put_env(
      :symmetry_control,
      :dreaming,
      Keyword.put(Application.get_env(:symmetry_control, :dreaming), :daily_budget_microusd, 50_000)
    )

    assert {:error, :budget_exhausted} = Dreaming.claim(ctx.project.id, owner: "worker-a")
  end

  test "dream run below eight sessions claims once eight exist", ctx do
    Application.put_env(
      :symmetry_control,
      :dreaming,
      Keyword.put(Application.get_env(:symmetry_control, :dreaming), :min_sessions, 8)
    )

    for index <- 1..7 do
      seed_session(ctx, "session-#{index}", ["content #{index}"])
    end

    assert {:error, :insufficient_evidence} = Dreaming.claim(ctx.project.id, owner: "worker-a")

    seed_session(ctx, "session-8", ["content eight"])
    assert {:ok, claim} = Dreaming.claim(ctx.project.id, owner: "worker-a")
    assert length(claim.turns) == 8
  end

  test "quarantined input revokes a claim commit", ctx do
    seed_session(ctx, "quarantined-input", ["sensitive"])

    {:ok, claim} = Dreaming.claim(ctx.project.id, owner: "worker-a")
    [input] = claim.turns

    {:ok, _} =
      Quarantine.quarantine(ctx.credential, %{
        "schema_version" => "symmetry.v2.archive_quarantine_request",
        "turn_ids" => [input["turn_id"]]
      })

    proposal = proposal(claim, "quarantined-note", "sensitive")
    assert {:error, :quarantined_input} = Commit.commit(claim.claim_id, claim.attempt_id, "worker-a", proposal)
    assert Repo.aggregate(MemoryRevision, :count) == 0
  end

  test "quarantine redacts direct and transitive dependent revisions", ctx do
    seed_session(ctx, "transitive-source", ["transitive source fact"])

    {:ok, first} = Dreaming.claim(ctx.project.id, owner: "worker-a")
    proposal_a = proposal(first, "transitive-a", "transitive source fact")
    assert {:ok, committed_a} = Commit.commit(first.claim_id, first.attempt_id, "worker-a", proposal_a)
    [note_a] = committed_a["notes"]

    seed_session(ctx, "transitive-dependent", ["dependent fact"])

    {:ok, second} = Dreaming.claim(ctx.project.id, owner: "worker-b")
    source_turn = hd(first.turns)
    assert source_turn["turn_id"] in second.prompt["transitive_turn_ids"]

    proposal_b = proposal(second, "transitive-b", "dependent fact")
    assert {:ok, committed_b} = Commit.commit(second.claim_id, second.attempt_id, "worker-b", proposal_b)
    [note_b] = committed_b["notes"]

    transitive_inputs =
      Repo.all(from(i in MemoryRevisionInput, where: i.revision_id == ^note_b["revision_id"]))

    assert Enum.any?(transitive_inputs, &(&1.turn_id == source_turn["turn_id"]))

    {:ok, _} =
      Quarantine.quarantine(ctx.credential, %{
        "schema_version" => "symmetry.v2.archive_quarantine_request",
        "turn_ids" => [source_turn["turn_id"]]
      })

    for note <- [note_a, note_b] do
      revision = Repo.get!(MemoryRevision, note["revision_id"])
      assert revision.is_quarantined
      assert revision.title == ""
      assert revision.summary_line == ""
      assert revision.body_markdown == ""

      citations = Repo.all(from(c in MemoryCitation, where: c.revision_id == ^revision.id))
      assert citations != []
      assert Enum.all?(citations, &(&1.is_quarantined and &1.excerpt == ""))
    end
  end

  test "approval, human edit, and rejection advance the memory lifecycle", ctx do
    seed_session(ctx, "lifecycle", ["lifecycle fact"])

    {:ok, claim} = Dreaming.claim(ctx.project.id, owner: "worker-a")
    proposal = proposal(claim, "lifecycle-note", "lifecycle fact")
    assert {:ok, result} = Commit.commit(claim.claim_id, claim.attempt_id, "worker-a", proposal)
    [note] = result["notes"]

    assert {:ok, approved} =
             Lifecycle.approve(ctx.credential, note["revision_id"])

    assert approved["state"] == "active"
    revision = Repo.get!(MemoryRevision, note["revision_id"])
    assert revision.human_verified

    assert {:ok, edited} =
             Lifecycle.edit(ctx.credential, note["note_id"], %{
               "title" => "Human title",
               "summary_line" => "Human summary",
               "body_markdown" => "Human body"
             })

    human = Repo.get!(MemoryRevision, edited["revision_id"])
    assert human.authored_by_kind == "human"
    assert human.human_verified
    assert Repo.get!(MemoryNote, note["note_id"]).current_revision_id == human.id

    assert {:ok, rejected} =
             Lifecycle.reject(ctx.credential, human.id)

    assert rejected["state"] == "archived"
    assert Repo.get!(MemoryNote, note["note_id"]).state == "archived"
  end

  test "the Oban worker claims, calls the configured model, and commits", ctx do
    seed_session(ctx, "worker-session", ["worker fact"])

    Application.put_env(
      :symmetry_control,
      :dreaming,
      Keyword.put(Application.get_env(:symmetry_control, :dreaming), :model, SymmetryControl.Archive.Dreaming.StubModel)
    )

    job = %Oban.Job{id: 4242, args: %{"project_id" => ctx.project.id}}

    assert :ok = SymmetryControl.Archive.Dreaming.Worker.perform(job)
    assert Repo.aggregate(MemoryRevision, :count) == 1
    assert Repo.aggregate(MemoryCitation, :count) == 1
  end

  test "retention expires referenced payload in place and deletes unreferenced turns", ctx do
    seed_session(ctx, "retention-referenced", ["kept lineage"])

    {:ok, claim} = Dreaming.claim(ctx.project.id, owner: "worker-a")
    proposal = proposal(claim, "retention-note", "kept lineage")
    assert {:ok, _} = Commit.commit(claim.claim_id, claim.attempt_id, "worker-a", proposal)

    seed_session(ctx, "retention-unreferenced", ["delete me"])

    {expired, deleted} =
      SymmetryControl.Archive.Retention.expire_turns([ctx.project.id], DateTime.shift(DateTime.utc_now(), minute: 1))

    assert expired == 1
    assert deleted == 1

    referenced =
      Repo.one!(
        from(t in CollectedTurn,
          join: s in CollectedSession,
          on: s.id == t.session_id,
          where: s.native_session_id == "retention-referenced"
        )
      )

    assert referenced.payload_expired_at
    assert referenced.content_text == ""
    assert referenced.files_touched == []
    assert referenced.tool_name == nil

    assert Repo.aggregate(
             from(t in CollectedTurn,
               join: s in CollectedSession,
               on: s.id == t.session_id,
               where: s.native_session_id == "retention-unreferenced"
             ),
             :count
           ) == 0

    assert Repo.aggregate(from(i in MemoryRevisionInput, where: i.turn_id == ^referenced.id), :count) == 1
  end

  defp seed_session(ctx, native_id, contents) do
    turns = contents |> Enum.with_index(1) |> Enum.map(fn {content, seq} -> turn(seq, content) end)

    response =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{"native_session_id" => native_id, "turns" => turns}
        ])
      )

    [session] = response["sessions"]
    mark_terminal!(session["session_id"])
    session["session_id"]
  end

  defp proposal(claim, slug, excerpt) do
    first = hd(claim.turns)

    citations =
      if excerpt do
        [%{"turn_id" => first["turn_id"], "excerpt" => excerpt}]
      else
        []
      end

    %{
      "notes" => [
        %{
          "slug" => slug,
          "category" => "repo_gotcha",
          "title" => "Archive invariant",
          "summary_line" => "Immutable archive turns",
          "body_markdown" => "## Body\nDetails.",
          "citations" => citations
        }
      ]
    }
  end

  defp insert_human_note(ctx, slug) do
    note_id = UUID.generate()
    revision_id = UUID.generate()

    Repo.insert_all(MemoryNote, [
      %{
        id: note_id,
        project_id: ctx.project.id,
        slug: slug,
        category: "repo_gotcha",
        state: "active",
        lock_version: 1,
        inserted_at: DateTime.utc_now(),
        updated_at: DateTime.utc_now()
      }
    ])

    Repo.insert_all(MemoryRevision, [
      %{
        id: revision_id,
        note_id: note_id,
        project_id: ctx.project.id,
        revision: 1,
        title: "Human note",
        summary_line: "Human curated",
        body_markdown: "Human body",
        authored_by_kind: "human",
        authored_by_user_id: ctx.user.id,
        human_verified: true,
        is_quarantined: false,
        inserted_at: DateTime.utc_now()
      }
    ])

    Repo.update_all(from(n in MemoryNote, where: n.id == ^note_id), set: [current_revision_id: revision_id])

    note_id
  end
end

defmodule SymmetryControl.Archive.Dreaming.StubModel do
  @moduledoc false
  @behaviour SymmetryControl.Archive.Dreaming.Model

  @impl true
  def propose(%{"turns" => [turn | _]} = _payload) do
    {:ok,
     %{
       "notes" => [
         %{
           "slug" => "stub-worker-note",
           "category" => "repo_gotcha",
           "title" => "Stub worker note",
           "summary_line" => "Committed by the deterministic stub",
           "body_markdown" => "body",
           "citations" => [
             %{"turn_id" => turn["turn_id"], "excerpt" => turn["content_text"]}
           ]
         }
       ]
     }}
  end
end
