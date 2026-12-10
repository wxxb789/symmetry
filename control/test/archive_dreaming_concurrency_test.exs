defmodule SymmetryControl.ArchiveDreamingConcurrencyTest do
  @moduledoc """
  Proves Dream commit and quarantine serialize on the real PostgreSQL 18 row
  locks: `FOR SHARE` over every consumed input versus quarantine's `FOR UPDATE`.
  """

  use ExUnit.Case, async: false

  import Ecto.Query
  import SymmetryControl.ArchiveFixtures

  alias Ecto.Adapters.SQL.Sandbox
  alias SymmetryControl.Accounts
  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.Archive.Dreaming
  alias SymmetryControl.Archive.Dreaming.Commit
  alias SymmetryControl.Archive.Dreaming.Lifecycle
  alias SymmetryControl.Archive.Ingest
  alias SymmetryControl.Archive.MemoryCitation
  alias SymmetryControl.Archive.MemoryRevision
  alias SymmetryControl.Archive.Quarantine
  alias SymmetryControl.Credentials
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs
  alias SymmetryControl.Vault.Binary

  setup do
    :ok = Sandbox.checkout(Repo, sandbox: false)

    previous = Application.get_env(:symmetry_control, :dreaming)

    Application.put_env(
      :symmetry_control,
      :dreaming,
      Keyword.merge(previous || [],
        min_sessions: 1,
        daily_budget_microusd: 10_000_000,
        attempt_budget_microusd: 100_000,
        lease_seconds: 120,
        max_input_bytes: 192 * 1024
      )
    )

    user = SymmetryControl.AuthFixtures.user()
    {instance, token} = SymmetryControl.AuthFixtures.instance(user)
    team = Accounts.ensure_team!()
    project = project(team)
    repository = repository(project, "org/concurrency-#{System.unique_integer([:positive])}")
    {:ok, credential} = Accounts.authenticate_instance(token)

    on_exit(fn ->
      :ok = Sandbox.checkout(Repo, sandbox: false)
      cleanup(project.id)
      Sandbox.checkin(Repo)

      if previous do
        Application.put_env(:symmetry_control, :dreaming, previous)
      else
        Application.delete_env(:symmetry_control, :dreaming)
      end
    end)

    %{
      user: user,
      instance: instance,
      token: token,
      project: project,
      repository: repository,
      credential: credential
    }
  end

  test "quarantine holding FOR UPDATE blocks a Dream commit; the commit aborts", ctx do
    claim = seed_claim(ctx)
    [input] = claim.turns
    proposal = proposal(claim, "quarantine-wins", input["content_text"])

    attach_blocker([:symmetry_control, :archive, :quarantine, :locked], [input["turn_id"]])

    quarantine_task =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          Quarantine.quarantine(ctx.credential, %{
            "schema_version" => "symmetry.v2.archive_quarantine_request",
            "turn_ids" => [input["turn_id"]]
          })
        after
          Sandbox.checkin(Repo)
        end
      end)

    assert_receive {:locked, pid}, 2_000
    assert pid == quarantine_task.pid

    commit_task =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          Commit.commit(claim.claim_id, claim.attempt_id, claim.owner, proposal)
        after
          Sandbox.checkin(Repo)
        end
      end)

    assert eventually(fn -> waiting_on_lock?("FOR SHARE") end)

    send(quarantine_task.pid, {:release, self()})
    assert {:ok, _} = Task.await(quarantine_task, 10_000)
    assert {:error, :quarantined_input} = Task.await(commit_task, 10_000)

    assert Repo.aggregate(from(r in MemoryRevision, where: r.project_id == ^ctx.project.id), :count) == 0
  end

  test "Dream commit holding FOR SHARE blocks quarantine until the revision publishes", ctx do
    claim = seed_claim(ctx)
    [input] = claim.turns
    proposal = proposal(claim, "dream-wins", input["content_text"])

    attach_blocker([:symmetry_control, :archive, :dreaming, :locked], [claim.attempt_id])

    commit_task =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          Commit.commit(claim.claim_id, claim.attempt_id, claim.owner, proposal)
        after
          Sandbox.checkin(Repo)
        end
      end)

    assert_receive {:locked, pid}, 2_000
    assert pid == commit_task.pid

    quarantine_task =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          Quarantine.quarantine(ctx.credential, %{
            "schema_version" => "symmetry.v2.archive_quarantine_request",
            "turn_ids" => [input["turn_id"]]
          })
        after
          Sandbox.checkin(Repo)
        end
      end)

    assert eventually(fn -> waiting_on_lock?("FOR UPDATE") end)

    send(commit_task.pid, {:release, self()})
    assert {:ok, result} = Task.await(commit_task, 10_000)
    assert [note] = result["notes"]

    assert {:ok, _} = Task.await(quarantine_task, 10_000)

    revision = Repo.get!(MemoryRevision, note["revision_id"])
    assert revision.is_quarantined
    assert revision.title == ""
    assert revision.summary_line == ""
    assert revision.body_markdown == ""

    [citation] = Repo.all(from(c in MemoryCitation, where: c.revision_id == ^revision.id))
    assert citation.is_quarantined
    assert citation.excerpt == ""
  end

  test "P1-5: pre-dispatch prepare_dispatch serializes with partial-session quarantine and never returns quarantined data",
       ctx do
    response =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{
            "native_session_id" => "p1-5-partial-#{System.unique_integer([:positive])}",
            "turns" => [turn(1, "clean turn"), turn(2, "secret turn")]
          }
        ])
      )

    [session] = response["sessions"]
    [_t1, t2] = session["turns"]
    mark_terminal!(session["session_id"])
    {:ok, claim} = Dreaming.claim(ctx.project.id, owner: "worker-p1-5")

    attach_blocker([:symmetry_control, :archive, :quarantine, :locked], [t2["turn_id"]])

    quarantine_task =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          Quarantine.quarantine(ctx.credential, %{
            "schema_version" => "symmetry.v2.archive_quarantine_request",
            "turn_ids" => [t2["turn_id"]]
          })
        after
          Sandbox.checkin(Repo)
        end
      end)

    assert_receive {:locked, pid}, 2_000
    assert pid == quarantine_task.pid

    dispatch_task =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          Dreaming.prepare_dispatch(claim)
        after
          Sandbox.checkin(Repo)
        end
      end)

    assert eventually(fn -> waiting_on_lock?("FOR SHARE") end)
    send(quarantine_task.pid, {:release, self()})
    assert {:ok, _} = Task.await(quarantine_task, 10_000)
    assert {:error, :quarantined_input} = Task.await(dispatch_task, 10_000)
  end

  test "P1-12: concurrent review (approve/reject) and edit on the same note never deadlock", ctx do
    claim = seed_claim(ctx)
    [input] = claim.turns
    proposal = proposal(claim, "concurrent-review-edit", input["content_text"])
    {:ok, result} = Commit.commit(claim.claim_id, claim.attempt_id, claim.owner, proposal)
    [note] = result["notes"]

    tasks =
      for i <- 1..8 do
        Task.async(fn ->
          :ok = Sandbox.checkout(Repo, sandbox: false)

          try do
            if rem(i, 2) == 0 do
              Lifecycle.approve(ctx.credential, note["revision_id"])
            else
              Lifecycle.edit(ctx.credential, note["note_id"], %{
                "title" => "Edit #{i}",
                "summary_line" => "Summary #{i}",
                "body_markdown" => "Body #{i}"
              })
            end
          after
            Sandbox.checkin(Repo)
          end
        end)
      end

    outcomes = Task.await_many(tasks, 10_000)

    assert Enum.all?(outcomes, fn
             {:ok, _} -> true
             {:error, :revision_superseded} -> true
             _ -> false
           end)
  end

  test "P2-6: concurrent Credentials.fetch and Quarantine rotation share credential->lease lock order without deadlocking",
       ctx do
    team = Accounts.ensure_team!()
    {:ok, enc} = Binary.dump("concurrent-secret")
    cred_name = "CONC_CRED_#{System.unique_integer([:positive])}"

    Repo.insert_all("team_credentials", [
      %{
        team_id: Ecto.UUID.dump!(team.id),
        project_id: Ecto.UUID.dump!(ctx.project.id),
        name: cred_name,
        kind: "OPENAI_API_KEY",
        ciphertext: enc
      }
    ])

    workroom =
      "workrooms"
      |> Repo.insert_all([%{project_id: Ecto.UUID.dump!(ctx.project.id)}], returning: [:id])
      |> elem(1)
      |> hd()

    request =
      "execution_requests"
      |> Repo.insert_all(
        [
          %{
            workroom_id: workroom.id,
            kind: "chat_turn",
            disposition: "wake",
            access_mode: "writer",
            cause_event_seq: System.unique_integer([:positive]),
            epoch_id: 0
          }
        ],
        returning: [:id]
      )
      |> elem(1)
      |> hd()

    claim_id = Ecto.UUID.generate()
    run_token = Token.random("sym_run_", 32)
    expires_at = DateTime.shift(DateTime.utc_now(), minute: 5)

    run =
      "runs"
      |> Repo.insert_all(
        [
          %{
            execution_request_id: request.id,
            instance_id: Ecto.UUID.dump!(ctx.instance.id),
            generation: 1,
            claim_id: Ecto.UUID.dump!(claim_id),
            access_mode: "writer",
            state: "running"
          }
        ],
        returning: [:id]
      )
      |> elem(1)
      |> hd()

    Repo.insert_all("leases", [
      %{
        run_id: run.id,
        claim_id: Ecto.UUID.dump!(claim_id),
        lease_token_sha256: Token.hash(run_token),
        runtime_epoch: 0,
        expires_at: expires_at
      }
    ])

    run_id = Ecto.UUID.load!(run.id)

    fence = %{
      "run_id" => run_id,
      "claim_id" => claim_id,
      "generation" => 1,
      "runtime_epoch" => 0
    }

    assert {:ok, _} = Credentials.fetch(ctx.instance.id, cred_name, fence, ctx.credential)

    resp =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{
            "native_session_id" => "conc-cred-#{System.unique_integer([:positive])}",
            "origin" => "symmetry_run",
            "run_id" => run_id,
            "turns" => [turn(1, "leaked under contention")]
          }
        ])
      )

    t_id = hd(hd(resp["sessions"])["turns"])["turn_id"]

    fetch_tasks =
      for _ <- 1..6 do
        Task.async(fn ->
          :ok = Sandbox.checkout(Repo, sandbox: false)

          try do
            Credentials.fetch(ctx.instance.id, cred_name, fence, ctx.credential)
          after
            Sandbox.checkin(Repo)
          end
        end)
      end

    quarantine_task =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          Quarantine.quarantine(ctx.credential, %{
            "schema_version" => "symmetry.v2.archive_quarantine_request",
            "turn_ids" => [t_id]
          })
        after
          Sandbox.checkin(Repo)
        end
      end)

    assert {:ok, %{"rotation_flagged" => true}} = Task.await(quarantine_task, 10_000)
    fetch_results = Task.await_many(fetch_tasks, 10_000)

    assert Enum.all?(fetch_results, fn
             {:ok, _} -> true
             {:error, :credential_rotation_required} -> true
             {:error, :run_fence_stale} -> true
             _ -> false
           end)
  end

  test "P1-12: concurrent Quarantine and Lifecycle approve/edit on the same note/revision never deadlock", ctx do
    claim = seed_claim(ctx)
    [input] = claim.turns
    proposal = proposal(claim, "quarantine-vs-lifecycle", input["content_text"])
    {:ok, result} = Commit.commit(claim.claim_id, claim.attempt_id, claim.owner, proposal)
    [note] = result["notes"]

    lifecycle_tasks =
      for i <- 1..6 do
        Task.async(fn ->
          :ok = Sandbox.checkout(Repo, sandbox: false)

          try do
            if rem(i, 2) == 0 do
              Lifecycle.approve(ctx.credential, note["revision_id"])
            else
              Lifecycle.edit(ctx.credential, note["note_id"], %{
                "title" => "Concurrent Edit #{i}",
                "summary_line" => "Summary #{i}",
                "body_markdown" => "Body #{i}"
              })
            end
          after
            Sandbox.checkin(Repo)
          end
        end)
      end

    quarantine_task =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          Quarantine.quarantine(ctx.credential, %{
            "schema_version" => "symmetry.v2.archive_quarantine_request",
            "turn_ids" => [input["turn_id"]]
          })
        after
          Sandbox.checkin(Repo)
        end
      end)

    assert {:ok, %{"quarantined_turns" => 1}} = Task.await(quarantine_task, 10_000)
    outcomes = Task.await_many(lifecycle_tasks, 10_000)

    assert Enum.all?(outcomes, fn
             {:ok, _} -> true
             {:error, :revision_quarantined} -> true
             {:error, :revision_superseded} -> true
             _ -> false
           end)
  end

  test "P2-6: concurrent Quarantine + Credentials.fetch + Ingest + Runs.settle_terminal never deadlock", ctx do
    team = Accounts.ensure_team!()
    {:ok, enc} = Binary.dump("four-way-secret")
    cred_name = "FOUR_WAY_CRED_#{System.unique_integer([:positive])}"

    Repo.insert_all("team_credentials", [
      %{
        team_id: Ecto.UUID.dump!(team.id),
        project_id: Ecto.UUID.dump!(ctx.project.id),
        name: cred_name,
        kind: "OPENAI_API_KEY",
        ciphertext: enc
      }
    ])

    workroom =
      "workrooms"
      |> Repo.insert_all([%{project_id: Ecto.UUID.dump!(ctx.project.id)}], returning: [:id])
      |> elem(1)
      |> hd()

    request =
      "execution_requests"
      |> Repo.insert_all(
        [
          %{
            workroom_id: workroom.id,
            kind: "chat_turn",
            disposition: "wake",
            access_mode: "writer",
            cause_event_seq: System.unique_integer([:positive]),
            epoch_id: 0
          }
        ],
        returning: [:id]
      )
      |> elem(1)
      |> hd()

    claim_id = Ecto.UUID.generate()
    run_token = Token.random("sym_run_", 32)
    expires_at = DateTime.shift(DateTime.utc_now(), minute: 5)

    run =
      "runs"
      |> Repo.insert_all(
        [
          %{
            execution_request_id: request.id,
            instance_id: Ecto.UUID.dump!(ctx.instance.id),
            generation: 1,
            claim_id: Ecto.UUID.dump!(claim_id),
            access_mode: "writer",
            state: "running"
          }
        ],
        returning: [:id]
      )
      |> elem(1)
      |> hd()

    Repo.insert_all("leases", [
      %{
        run_id: run.id,
        claim_id: Ecto.UUID.dump!(claim_id),
        lease_token_sha256: Token.hash(run_token),
        runtime_epoch: 0,
        expires_at: expires_at
      }
    ])

    run_id = Ecto.UUID.load!(run.id)
    fence = %{"run_id" => run_id, "claim_id" => claim_id, "generation" => 1, "runtime_epoch" => 0}
    assert {:ok, _} = Credentials.fetch(ctx.instance.id, cred_name, fence, ctx.credential)

    native = "four-way-sess-#{System.unique_integer([:positive])}"

    resp =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{
            "native_session_id" => native,
            "origin" => "symmetry_run",
            "run_id" => run_id,
            "turns" => [turn(1, "initial leaked turn")]
          }
        ])
      )

    t_id = hd(hd(resp["sessions"])["turns"])["turn_id"]

    fetch_tasks =
      for _ <- 1..3 do
        Task.async(fn ->
          :ok = Sandbox.checkout(Repo, sandbox: false)

          try do
            Credentials.fetch(ctx.instance.id, cred_name, fence, ctx.credential)
          after
            Sandbox.checkin(Repo)
          end
        end)
      end

    ingest_tasks =
      for seq <- 2..4 do
        Task.async(fn ->
          :ok = Sandbox.checkout(Repo, sandbox: false)

          try do
            Ingest.ingest(
              ctx.credential,
              body(ctx.instance, ctx.repository, [
                %{
                  "native_session_id" => native,
                  "origin" => "symmetry_run",
                  "run_id" => run_id,
                  "turns" => [turn(seq, "concurrent turn #{seq}")]
                }
              ])
            )
          after
            Sandbox.checkin(Repo)
          end
        end)
      end

    settle_task =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          Runs.settle_terminal(
            run_id,
            Ecto.UUID.generate(),
            %{
              "schema_version" => "symmetry.v2.terminal_transition",
              "run_id" => run_id,
              "claim_id" => claim_id,
              "generation" => 1,
              "runtime_epoch" => 0,
              "state" => "succeeded",
              "summary" => "done"
            },
            ctx.credential
          )
        after
          Sandbox.checkin(Repo)
        end
      end)

    quarantine_task =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          Quarantine.quarantine(ctx.credential, %{
            "schema_version" => "symmetry.v2.archive_quarantine_request",
            "turn_ids" => [t_id]
          })
        after
          Sandbox.checkin(Repo)
        end
      end)

    assert {:ok, %{"rotation_flagged" => true}} = Task.await(quarantine_task, 10_000)
    assert {:ok, {:accepted, _}} = Task.await(settle_task, 10_000)

    for res <- Task.await_many(ingest_tasks, 10_000) do
      assert match?({:ok, _}, res)
    end

    for res <- Task.await_many(fetch_tasks, 10_000) do
      assert res in [{:error, :credential_rotation_required}, {:error, :run_fence_stale}] or match?({:ok, _}, res)
    end
  end

  test "P1-12: concurrent multi-note [B, A] Dream commit vs [A, B] Quarantine never deadlocks", ctx do
    r_seed =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{
            "native_session_id" => "p1-12-seed-#{System.unique_integer([:positive])}",
            "outcome" => "succeeded",
            "turns" => [
              turn(1, "historical quarantine trigger alpha beta"),
              turn(2, "clean current evidence alpha beta")
            ]
          }
        ])
      )

    [t_hist, _t_clean] = hd(r_seed["sessions"])["turns"]
    {:ok, c1} = Dreaming.claim(ctx.project.id, owner: "seed-1")

    prop1 = %{
      "notes" => [
        %{
          "slug" => "note-alpha",
          "category" => "repo_gotcha",
          "title" => "Alpha v1",
          "summary_line" => "Alpha v1",
          "body_markdown" => "Alpha v1 body",
          "citations" => [%{"turn_id" => t_hist["turn_id"], "excerpt" => "historical quarantine trigger"}]
        },
        %{
          "slug" => "note-beta",
          "category" => "repo_gotcha",
          "title" => "Beta v1",
          "summary_line" => "Beta v1",
          "body_markdown" => "Beta v1 body",
          "citations" => [%{"turn_id" => t_hist["turn_id"], "excerpt" => "historical quarantine trigger"}]
        }
      ]
    }

    {:ok, res1} = Commit.commit(c1.claim_id, c1.attempt_id, c1.owner, prop1)
    [n1, n2] = res1["notes"]
    {slug_high, slug_low} = if n1["note_id"] > n2["note_id"], do: {n1["slug"], n2["slug"]}, else: {n2["slug"], n1["slug"]}

    {:ok, _} =
      Lifecycle.edit(ctx.credential, n1["note_id"], %{"title" => "A2", "summary_line" => "A2", "body_markdown" => "A2"})

    {:ok, _} =
      Lifecycle.edit(ctx.credential, n2["note_id"], %{"title" => "B2", "summary_line" => "B2", "body_markdown" => "B2"})

    r_fresh =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{
            "native_session_id" => "p1-12-fresh-#{System.unique_integer([:positive])}",
            "outcome" => "succeeded",
            "turns" => [turn(1, "fresh disjoint turn evidence")]
          }
        ])
      )

    [t_fresh] = hd(r_fresh["sessions"])["turns"]
    {:ok, c2} = Dreaming.claim(ctx.project.id, owner: "dream-ba")

    prop_ba = %{
      "notes" => [
        %{
          "slug" => slug_high,
          "category" => "repo_gotcha",
          "title" => "High updated",
          "summary_line" => "High",
          "body_markdown" => "High body",
          "citations" => [%{"turn_id" => t_fresh["turn_id"], "excerpt" => "fresh disjoint turn"}]
        },
        %{
          "slug" => slug_low,
          "category" => "repo_gotcha",
          "title" => "Low updated",
          "summary_line" => "Low",
          "body_markdown" => "Low body",
          "citations" => [%{"turn_id" => t_fresh["turn_id"], "excerpt" => "fresh disjoint turn"}]
        }
      ]
    }

    dream_task =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          Commit.commit(c2.claim_id, c2.attempt_id, c2.owner, prop_ba)
        after
          Sandbox.checkin(Repo)
        end
      end)

    quarantine_task =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          Quarantine.quarantine(ctx.credential, %{
            "schema_version" => "symmetry.v2.archive_quarantine_request",
            "turn_ids" => [t_hist["turn_id"]]
          })
        after
          Sandbox.checkin(Repo)
        end
      end)

    assert {:ok, %{"quarantined_turns" => 1}} = Task.await(quarantine_task, 10_000)
    # Under P1-06 lineage inheritance, the human edits A2/B2 inherit `t_hist` so
    # Dream claim `c2` (whose Orient sees A2/B2) carries `t_hist` as an orient_transitive
    # dependency; depending on scheduling order, either Dream commits first (preserving
    # [slug_high, slug_low] order without deadlocking) or Quarantine revokes `c2` first
    # (`{:error, :quarantined_input}`). Either serialized outcome is valid and deadlock-free.
    case Task.await(dream_task, 10_000) do
      {:ok, %{"notes" => [out_first, out_second]}} ->
        assert out_first["slug"] == slug_high
        assert out_second["slug"] == slug_low

      {:error, :quarantined_input} ->
        assert true
    end
  end

  test "P2-6: concurrent reversed multi-session [B, A] Ingest vs [A, B] Quarantine never deadlocks", ctx do
    n_one = "p2-6-sess-one-#{System.unique_integer([:positive])}"
    n_two = "p2-6-sess-two-#{System.unique_integer([:positive])}"

    r_multi =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{"native_session_id" => n_one, "turns" => [turn(1, "s1 turn 1")]},
          %{"native_session_id" => n_two, "turns" => [turn(1, "s2 turn 1")]}
        ])
      )

    [s_one, s_two] = r_multi["sessions"]
    {n_high, n_low} = if s_one["session_id"] > s_two["session_id"], do: {n_one, n_two}, else: {n_two, n_one}
    t_ids = [hd(s_one["turns"])["turn_id"], hd(s_two["turns"])["turn_id"]]

    ingest_tasks =
      for seq <- 2..5 do
        Task.async(fn ->
          :ok = Sandbox.checkout(Repo, sandbox: false)

          try do
            Ingest.ingest(
              ctx.credential,
              body(ctx.instance, ctx.repository, [
                %{"native_session_id" => n_high, "turns" => [turn(seq, "high #{seq}")]},
                %{"native_session_id" => n_low, "turns" => [turn(seq, "low #{seq}")]}
              ])
            )
          after
            Sandbox.checkin(Repo)
          end
        end)
      end

    quarantine_task =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          Quarantine.quarantine(ctx.credential, %{
            "schema_version" => "symmetry.v2.archive_quarantine_request",
            "turn_ids" => t_ids
          })
        after
          Sandbox.checkin(Repo)
        end
      end)

    assert {:ok, %{"quarantined_turns" => 2}} = Task.await(quarantine_task, 10_000)

    for res <- Task.await_many(ingest_tasks, 10_000) do
      assert {:ok, %{"sessions" => [first_out, second_out]}} = res
      assert first_out["native_session_id"] == n_high
      assert second_out["native_session_id"] == n_low
    end
  end

  defp seed_claim(ctx) do
    response =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{
            "native_session_id" => "lock-#{System.unique_integer([:positive])}",
            "turns" => [turn(1, "lock marker content")]
          }
        ])
      )

    [session] = response["sessions"]
    mark_terminal!(session["session_id"])
    {:ok, claim} = Dreaming.claim(ctx.project.id, owner: "worker-lock")
    claim
  end

  defp proposal(claim, slug, excerpt) do
    [turn] = claim.turns

    %{
      "notes" => [
        %{
          "slug" => slug,
          "category" => "repo_gotcha",
          "title" => "Locked note",
          "summary_line" => "serialized",
          "body_markdown" => "body",
          "citations" => [%{"turn_id" => turn["turn_id"], "excerpt" => excerpt}]
        }
      ]
    }
  end

  defp attach_blocker(event, match_values) do
    test_pid = self()
    handler = "archive-lock-#{System.unique_integer([:positive])}"

    :telemetry.attach(
      handler,
      event,
      fn _event, _measurements, metadata, _config ->
        if Enum.any?(match_values, &(&1 in MetadataValues.values(metadata))) do
          send(test_pid, {:locked, self()})

          receive do
            {:release, _pid} -> :ok
          after
            5_000 -> :ok
          end
        end
      end,
      nil
    )

    on_exit(fn -> :telemetry.detach(handler) end)
  end

  defp waiting_on_lock?(marker) do
    %{rows: [[count]]} =
      Repo.query!(
        """
        SELECT count(*) FROM pg_stat_activity
        WHERE wait_event_type = 'Lock' AND query ILIKE '%' || $1 || '%'
        """,
        [marker]
      )

    count > 0
  end

  defp eventually(fun, attempts \\ 200)
  defp eventually(fun, 0), do: fun.()

  defp eventually(fun, attempts) do
    if fun.() do
      true
    else
      Process.sleep(10)
      eventually(fun, attempts - 1)
    end
  end

  defp cleanup(project_id) do
    dump = Ecto.UUID.dump!(project_id)

    statements = [
      "DELETE FROM room_events WHERE archive_session_id IN (SELECT id FROM collected_sessions WHERE project_id = $1)",
      "DELETE FROM memory_citations WHERE revision_id IN (SELECT id FROM memory_revisions WHERE project_id = $1)",
      "DELETE FROM memory_revision_inputs WHERE revision_id IN (SELECT id FROM memory_revisions WHERE project_id = $1)",
      "DELETE FROM memory_revisions WHERE project_id = $1",
      "DELETE FROM memory_notes WHERE project_id = $1",
      "DELETE FROM dream_attempt_inputs WHERE claim_attempt_id IN (SELECT a.claim_attempt_id FROM dream_claim_attempts a JOIN dream_batch_claims c ON c.id = a.dream_batch_id WHERE c.project_id = $1)",
      "DELETE FROM dream_claim_attempts WHERE dream_batch_id IN (SELECT id FROM dream_batch_claims WHERE project_id = $1)",
      "DELETE FROM dream_batch_claims WHERE project_id = $1",
      "DELETE FROM collected_turns WHERE session_id IN (SELECT id FROM collected_sessions WHERE project_id = $1)",
      "DELETE FROM collected_sessions WHERE project_id = $1",
      "DELETE FROM repositories WHERE project_id = $1",
      "DELETE FROM team_credential_grants WHERE run_id IN (SELECT r.id FROM runs r JOIN execution_requests er ON er.id = r.execution_request_id JOIN workrooms w ON w.id = er.workroom_id WHERE w.project_id = $1)",
      "DELETE FROM leases WHERE run_id IN (SELECT r.id FROM runs r JOIN execution_requests er ON er.id = r.execution_request_id JOIN workrooms w ON w.id = er.workroom_id WHERE w.project_id = $1)",
      "DELETE FROM runs WHERE execution_request_id IN (SELECT er.id FROM execution_requests er JOIN workrooms w ON w.id = er.workroom_id WHERE w.project_id = $1)",
      "DELETE FROM execution_requests WHERE workroom_id IN (SELECT id FROM workrooms WHERE project_id = $1)",
      "DELETE FROM workrooms WHERE project_id = $1",
      "DELETE FROM team_credentials WHERE project_id = $1",
      "DELETE FROM projects WHERE id = $1"
    ]

    Enum.each(statements, fn statement -> Repo.query!(statement, [dump]) end)
  end
end

defmodule MetadataValues do
  @moduledoc false

  def values(metadata) do
    metadata
    |> Map.values()
    |> Enum.flat_map(fn
      value when is_list(value) -> value
      value -> [value]
    end)
  end
end
