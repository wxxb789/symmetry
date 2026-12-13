defmodule SymmetryControl.ArchiveRound5HardeningTest do
  @moduledoc """
  Live PG 18.6 hardening tests for Goal 0014B Rounds 5-9 (P1-5, P1-6, P2-3, P2-4, P2-5, P2-6).
  """

  use ExUnit.Case, async: false

  import Ecto.Query
  import SymmetryControl.ArchiveFixtures

  alias Ecto.Adapters.SQL.Sandbox
  alias SymmetryControl.Accounts
  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.Archive.DreamBatchClaim
  alias SymmetryControl.Archive.DreamClaimAttempt
  alias SymmetryControl.Archive.Dreaming
  alias SymmetryControl.Archive.Dreaming.ReqModel
  alias SymmetryControl.Archive.Ingest
  alias SymmetryControl.Archive.Quarantine
  alias SymmetryControl.Archive.Recall
  alias SymmetryControl.Archive.ScanGrammar
  alias SymmetryControl.Archive.Wire
  alias SymmetryControl.Repo
  alias SymmetryControl.Vault.Binary

  setup do
    :ok = Sandbox.checkout(Repo, sandbox: false)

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
        max_input_bytes: 192 * 1024,
        max_output_tokens: 8_000,
        max_response_bytes: 128 * 1024,
        adhoc_idle_minutes: 30,
        worst_case_input_microusd_per_token: 15,
        worst_case_output_microusd_per_token: 75,
        worst_case_bytes_per_token: 1
      )
    )

    user = SymmetryControl.AuthFixtures.user()
    {instance, token} = SymmetryControl.AuthFixtures.instance(user)
    team = Accounts.ensure_team!()
    project = project(team)
    repository = repository(project, "org/r5-#{System.unique_integer([:positive])}")
    {:ok, instance_cred} = Accounts.authenticate_instance(token)
    {_recall, recall_token} = SymmetryControl.AuthFixtures.recall_token(user, instance)
    {_sess, raw_session} = SymmetryControl.AuthFixtures.session_token(user)
    {:ok, user_credential} = Accounts.authenticate_session(raw_session)
    {:ok, recall_credential} = Accounts.authenticate_recall(recall_token)

    on_exit(fn ->
      :ok = Sandbox.checkout(Repo, sandbox: false)
      cleanup_project(project.id)
      Sandbox.checkin(Repo)

      if previous,
        do: Application.put_env(:symmetry_control, :dreaming, previous),
        else: Application.delete_env(:symmetry_control, :dreaming)
    end)

    %{
      user: user,
      instance: instance,
      token: token,
      team: team,
      project: project,
      repository: repository,
      instance_cred: instance_cred,
      user_credential: user_credential,
      recall_credential: recall_credential
    }
  end

  test "P1-5: separate-connection synchronized lease takeover prevents stale worker dispatching->in_flight admission",
       ctx do
    {:ok, _} =
      Ingest.ingest(
        ctx.instance_cred,
        body(ctx.instance, ctx.repository, [
          %{
            "native_session_id" => "p1-5-takeover-#{System.unique_integer([:positive])}",
            "outcome" => "succeeded",
            "turns" => [turn(1, "concurrent takeover safety test")]
          }
        ])
      )

    {:ok, stale_claim} = Dreaming.claim(ctx.project.id, owner: "worker-stale")
    {:ok, _prompt} = Dreaming.prepare_dispatch(stale_claim)

    # Expire the stale worker's lease so worker-new can take over.
    expired_at = DateTime.shift(DateTime.utc_now(), second: -10)

    Repo.update_all(
      from(c in DreamBatchClaim, where: c.id == ^stale_claim.claim_id),
      set: [lease_expires_at: expired_at]
    )

    parent = self()

    # Worker 2 takes over the claim on a separate DB connection and holds the
    # dream_batch_claims FOR UPDATE lock while stale worker attempts admission!
    takeover_task =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          {:ok, new_claim} =
            Repo.transaction(fn ->
              # Lock project & claim row first, notify parent, wait for stale worker
              # to block on dream_batch_claims FOR UPDATE, then commit takeover.
              Repo.query!("SELECT id FROM projects WHERE id = $1::uuid FOR UPDATE", [Ecto.UUID.dump!(ctx.project.id)])

              claim_row =
                Repo.one!(from c in DreamBatchClaim, where: c.id == ^stale_claim.claim_id, lock: "FOR UPDATE")

              send(parent, {:takeover_locked, self()})

              receive do
                {:proceed_takeover, ^parent} -> :ok
              after
                5_000 -> raise "timed out waiting for stale worker contention"
              end

              new_attempt_id = Ecto.UUID.generate()
              fresh_expiry = DateTime.shift(DateTime.utc_now(), minute: 2)

              Repo.update_all(
                from(c in DreamBatchClaim, where: c.id == ^claim_row.id),
                set: [
                  claim_owner: "worker-new",
                  claim_attempt_id: new_attempt_id,
                  lease_expires_at: fresh_expiry,
                  retry_count: claim_row.retry_count + 1
                ]
              )

              new_attempt_id
            end)

          new_claim
        after
          Sandbox.checkin(Repo)
        end
      end)

    assert_receive {:takeover_locked, takeover_pid}, 3_000

    # Stale worker attempts atomic dispatching -> in_flight on its own connection.
    stale_admit_task =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          Dreaming.admit_dispatch_egress(
            stale_claim.claim_id,
            stale_claim.attempt_id,
            stale_claim.owner,
            stale_claim.orient_revisions
          )
        after
          Sandbox.checkin(Repo)
        end
      end)

    # Confirm stale worker is actually blocked on PG row lock before takeover commits.
    assert eventually(fn -> waiting_on_lock?("dream_batch_claims") end)

    send(takeover_pid, {:proceed_takeover, parent})
    new_attempt_id = Task.await(takeover_task, 10_000)
    assert is_binary(new_attempt_id)

    # Stale worker MUST fail with :stale_claim and MUST NOT transition to in_flight!
    assert {:error, :stale_claim} = Task.await(stale_admit_task, 10_000)

    stale_attempt = Repo.get!(DreamClaimAttempt, stale_claim.attempt_id)
    assert stale_attempt.dispatch_state == "dispatching"
    assert stale_attempt.admitted_at == nil
  end

  test "P1-6: fixed-point max_cost_microusd converges at exact 1,666 -> 1,667 -> 1,668 digit boundary & ReqModel rejects unknown pricing",
       ctx do
    Application.put_env(
      :symmetry_control,
      :dreaming,
      Keyword.merge(Application.get_env(:symmetry_control, :dreaming),
        attempt_budget_microusd: 1_000,
        max_output_tokens: 1_000,
        worst_case_input_microusd_per_token: 15,
        worst_case_output_microusd_per_token: 75,
        worst_case_bytes_per_token: 1
      )
    )

    # Construct a base prompt with 4-digit floor `1000` whose exact JSON size is 1,666 bytes:
    # - pass 1: 1,666B -> 1666*15 + 1000*75 = 99,990 (5 digits -> grows payload to 1,667B)
    # - pass 2: 1,667B -> 1667*15 + 1000*75 = 100,005 (6 digits -> grows payload to 1,668B)
    # - pass 3: 1,668B -> 1668*15 + 1000*75 = 100,020 (6 digits -> stays 1,668B, FIXED POINT!)
    template = %{
      "project_id" => ctx.project.id,
      "max_output_tokens" => 1_000,
      "max_tokens" => 1_000,
      "max_completion_tokens" => 1_000,
      "max_cost_microusd" => 1_000,
      "orient" => [],
      "turns" => [%{"content_text" => ""}],
      "transitive_turn_ids" => []
    }

    base_len = byte_size(Jason.encode!(template))
    pad_len = 1_666 - base_len
    assert pad_len > 0

    boundary_prompt = Map.put(template, "turns", [%{"content_text" => String.duplicate("a", pad_len)}])
    assert byte_size(Jason.encode!(boundary_prompt)) == 1_666

    assert {:ok, {final_prompt, final_bytes, reserved}} =
             Dreaming.resolve_fixed_point_prompt(boundary_prompt, 1_000, 1_000)

    assert final_bytes == 1_668
    assert byte_size(Jason.encode!(final_prompt)) == 1_668
    assert reserved == 100_020
    assert final_prompt["max_cost_microusd"] == 100_020
    assert Dreaming.worst_case_attempt_microusd(final_bytes, 1_000) == reserved

    # Iteration exhaustion MUST fail closed with {:error, :cost_convergence_failed},
    # NEVER silently returning a cost computed from a different byte width!
    assert {:error, :cost_convergence_failed} =
             Dreaming.resolve_fixed_point_prompt(boundary_prompt, 1_000, 1_000, 1)

    # ReqModel MUST reject unconfigured/unknown model pricing with zero spend before HTTP!
    Application.put_env(
      :symmetry_control,
      :dreaming,
      Keyword.merge(Application.get_env(:symmetry_control, :dreaming),
        model_url: "http://dream.local/v1",
        model_name: "unconfigured-model-x",
        model_pricing: %{"known-model" => %{input_microusd_per_token: 15, output_microusd_per_token: 75}},
        req_plug: fn conn -> Plug.Conn.send_resp(conn, 500, "must never be called") end
      )
    )

    assert {:error, {:spend, 0, :unknown_model_pricing}} = ReqModel.propose(final_prompt)

    # Known model in :model_pricing with matching reservation succeeds locally!
    Application.put_env(
      :symmetry_control,
      :dreaming,
      Keyword.merge(Application.get_env(:symmetry_control, :dreaming),
        model_name: "known-model",
        req_plug: fn conn ->
          Plug.Conn.send_resp(
            conn,
            200,
            Jason.encode!(%{
              "notes" => [],
              "usage" => %{"prompt_tokens" => 10, "completion_tokens" => 5}
            })
          )
        end
      )
    )

    known_prompt = Map.put(final_prompt, "model", "known-model")
    assert {:ok, {known_final, _, _}} = Dreaming.resolve_fixed_point_prompt(known_prompt, 1_000, 1_000)

    assert {:ok, %{"notes" => [], "actual_spend_microusd" => 525, "usage_verified" => true}} =
             ReqModel.propose(known_final)

    # Exercise actual runtime.exs env-driven Dream pricing configuration without
    # incurring any external HTTP spend (both PER_1K rates and PRICING_JSON).
    runtime_path = Path.expand("../config/runtime.exs", __DIR__)

    with_env(
      %{
        "SYMMETRY_DREAM_MODEL_URL" => "http://dream.local/v1",
        "SYMMETRY_DREAM_MODEL_NAME" => "prod-dream-model",
        "SYMMETRY_DREAM_INPUT_MICROUSD_PER_1K" => "15000",
        "SYMMETRY_DREAM_OUTPUT_MICROUSD_PER_1K" => "75000",
        "SYMMETRY_DREAM_MODEL_PRICING_JSON" => nil
      },
      fn ->
        evaluated = Config.Reader.read!(runtime_path, env: :dev)
        dream_cfg = evaluated |> Keyword.fetch!(:symmetry_control) |> Keyword.fetch!(:dreaming)
        assert dream_cfg[:model_url] == "http://dream.local/v1"
        assert dream_cfg[:model_name] == "prod-dream-model"
        assert dream_cfg[:worst_case_input_microusd_per_token] == 15
        assert dream_cfg[:worst_case_output_microusd_per_token] == 75
        assert {:ok, {15, 75}} = Dreaming.resolve_rates(dream_cfg, "prod-dream-model", strict?: true)

        Application.put_env(
          :symmetry_control,
          :dreaming,
          Keyword.merge(dream_cfg,
            model_pricing: nil,
            max_input_bytes: 192 * 1024,
            max_output_tokens: 1_000,
            max_response_bytes: 128 * 1024,
            req_plug: fn conn ->
              Plug.Conn.send_resp(
                conn,
                200,
                Jason.encode!(%{"notes" => [], "usage" => %{"prompt_tokens" => 10, "completion_tokens" => 5}})
              )
            end
          )
        )

        env_prompt = Map.put(final_prompt, "model", "prod-dream-model")
        assert {:ok, {env_final, _, _}} = Dreaming.resolve_fixed_point_prompt(env_prompt, 1_000, 1_000)

        assert {:ok, %{"notes" => [], "actual_spend_microusd" => 525, "usage_verified" => true}} =
                 ReqModel.propose(env_final)
      end
    )

    with_env(
      %{
        "SYMMETRY_DREAM_MODEL_URL" => "http://dream.local/v1",
        "SYMMETRY_DREAM_MODEL_NAME" => "json-model",
        "SYMMETRY_DREAM_INPUT_MICROUSD_PER_1K" => nil,
        "SYMMETRY_DREAM_OUTPUT_MICROUSD_PER_1K" => nil,
        "SYMMETRY_DREAM_MODEL_PRICING_JSON" =>
          Jason.encode!(%{"json-model" => %{"input_microusd_per_1k" => 20_000, "output_microusd_per_1k" => 80_000}})
      },
      fn ->
        evaluated = Config.Reader.read!(runtime_path, env: :dev)
        dream_cfg = evaluated |> Keyword.fetch!(:symmetry_control) |> Keyword.fetch!(:dreaming)
        assert {:ok, {20, 80}} = Dreaming.resolve_rates(dream_cfg, "json-model", strict?: true)
        assert {:error, :unknown_model_pricing} = Dreaming.resolve_rates(dream_cfg, "other-model", strict?: true)
      end
    )
  end

  test "P2-3: live PG 18.6 boundary test for 1e3 (4B), 1.2e3 (4B), 1e-3 (5B), 1e1 (4B), 1e-20 (23B), 1.5e2 (5B), and 1.25e4 (5B) at 16,383 / 16,384 / 16,385 bytes",
       ctx do
    cases = [
      {"1e3", 1.0e3, "1000", 4},
      {"1.2e3", 1.2e3, "1200", 4},
      {"1e-3", 1.0e-3, "0.001", 5},
      {"1e1", 10.0, "10.0", 4},
      {"1e-20", 1.0e-20, "0.000000000000000000010", 23},
      {"1.5e2", 1.5e2, "150.0", 5},
      {"1.25e4", 1.25e4, "12500", 5}
    ]

    for {raw_lexeme, float_val, expected_pg_num, num_bytes} <- cases do
      %{rows: [[pg_txt, pg_len]]} =
        Repo.query!("SELECT ($1::jsonb)::text, octet_length(($1::jsonb)::text)", [%{"n" => float_val}])

      assert pg_txt == ~s({"n": #{expected_pg_num}})
      assert pg_len == 7 + num_bytes

      # Fixed overhead for `{"n": <expected_pg_num>, "p": ""}` = 16 + num_bytes.
      overhead = 16 + num_bytes

      for {target, expect_ok?} <- [{16_383, true}, {16_384, true}, {16_385, false}] do
        pad = String.duplicate("a", target - overhead)
        sp = %{"n" => float_val, "p" => pad}

        %{rows: [[actual_pg_len]]} = Repo.query!("SELECT octet_length(($1::jsonb)::text)", [sp])
        assert actual_pg_len == target

        # Inject raw wire numeric lexeme (exact Go/daemon representation).
        payload =
          body(ctx.instance, ctx.repository, [
            %{
              "native_session_id" => "p2-3-#{raw_lexeme}-#{target}-#{System.unique_integer([:positive])}",
              "turns" => [turn(1, "#{raw_lexeme} #{target}", %{"structured_payload" => %{"n" => "__NUM__", "p" => pad}})]
            }
          ])

        raw_json = String.replace(Jason.encode!(payload), ~s("__NUM__"), raw_lexeme)
        wire_res = Wire.decode_ingest(raw_json, nil)

        if expect_ok? do
          assert {:ok, decoded} = wire_res
          assert {:ok, _} = Ingest.ingest(ctx.instance_cred, decoded)
        else
          assert {:error, %{status: :unprocessable_entity, code: "structured_payload_too_large"}} = wire_res
        end
      end
    end
  end

  test "P2-4: ScanGrammar enforces default non-multiline RE2 subset (.* does NOT cross LF, bare * rejected)", _ctx do
    assert {:ok, re2_wild} = ScanGrammar.compile("foo.*bar")
    assert re2_wild.("fooXYZbar", "")
    assert re2_wild.("foobar", "")
    refute re2_wild.("fooXYZbaz", "")
    # Default RE2: `.` does NOT match `\n`!
    refute re2_wild.("foo\nbar", "")
    assert re2_wild.("line1\nfooXYZbar\nline3", "")

    # Default RE2 non-multiline anchors `^` / `$` bind to start/end of string, not inner lines.
    assert {:ok, anchored_start} = ScanGrammar.compile("^foo")
    assert anchored_start.("foo\nbar", "")
    refute anchored_start.("bar\nfoo", "")

    assert {:ok, anchored_end} = ScanGrammar.compile("bar$")
    assert anchored_end.("foo\nbar", "")
    refute anchored_end.("bar\nfoo", "")

    assert {:ok, whole_line} = ScanGrammar.compile("^.*$")
    assert whole_line.("single line", "tool\nwith\nlf")
    refute whole_line.("line1\nline2", "tool\nwith\nlf")

    # Bare `*` is NOT a glob wildcard in RE2 and MUST be rejected with {:error, :invalid}!
    assert {:error, :invalid} = ScanGrammar.compile("foo*bar")
    assert {:error, :invalid} = ScanGrammar.compile("*bar")
    assert {:error, :invalid} = ScanGrammar.compile("foo*")

    # `^$` matches empty only.
    assert {:ok, empty_only} = ScanGrammar.compile("^$")
    assert empty_only.("", "")
    refute empty_only.("abc", "def")

    # Escaped literals `\\|` and `\\*` match literally.
    assert {:ok, esc_pipe} = ScanGrammar.compile("a\\|b")
    assert esc_pipe.("a|b", "")
    refute esc_pipe.("a", "")

    assert {:ok, esc_star} = ScanGrammar.compile("foo\\*bar")
    assert esc_star.("foo*bar", "")
    refute esc_star.("fooXYZbar", "")

    # Literal-LF patterns MUST retain overlapping candidate starts before LF
    # while keeping `.*` non-dotall (matching Go regexp / default RE2).
    assert {:ok, lf_overlap} = ScanGrammar.compile("a\nx.*end")
    assert lf_overlap.("a\nx a\nx end", "")
    refute lf_overlap.("a\nx\nend", "")
    assert lf_overlap.("prefix a\nx middle end\ntrailing", "")
    refute lf_overlap.("a\nx middle\nend", "")

    # Multi-LF and anchored literal-LF semantics match default RE2.
    assert {:ok, multi_lf} = ScanGrammar.compile("a\n\nb")
    assert multi_lf.("xxa\n\nbxx", "")
    refute multi_lf.("xxa\nz\nbxx", "")

    assert {:ok, anchored_lf} = ScanGrammar.compile("^a\nx.*end$")
    assert anchored_lf.("a\nx mid end", "")
    refute anchored_lf.("z\na\nx mid end", "")
    refute anchored_lf.("a\nx mid end\nz", "")

    # Multi-LF literal-free wildcard patterns keep exact RE2 empty-line semantics.
    assert {:ok, lf_wild} = ScanGrammar.compile(".*\n\n.*")
    assert lf_wild.("foo\n\nbar", "")
    refute lf_wild.("foo\nmid\nbar", "")
    assert lf_wild.("\n\n", "")
  end

  test "P2-4 (Round 8): adversarial multi-LF literal and mixed scans hit turn 25 well under deadline & deadline exhaustion is explicit",
       ctx do
    all_lf = String.duplicate("\n", 32_768)
    lit_pattern = String.duplicate("\n", 254) <> "x"
    mixed_pattern = String.duplicate("\n", 248) <> "x.*y"
    matching_turn = String.duplicate("\n", 260) <> "x middle y"
    turns = Enum.map(1..24, &turn(&1, all_lf)) ++ [turn(25, matching_turn)]

    {:ok, %{"sessions" => [sess]}} =
      Ingest.ingest(
        ctx.instance_cred,
        body(ctx.instance, ctx.repository, [
          %{"native_session_id" => "p2-4-r8-late-hit-#{System.unique_integer([:positive])}", "turns" => turns}
        ])
      )

    session_id = sess["session_id"]

    scan = fn pat, extra ->
      Recall.execute(
        ctx.recall_credential,
        "symmetry_scan",
        Map.merge(%{"session_id" => session_id, "keyword_or_re2" => pat}, extra)
      )
    end

    for pat <- [lit_pattern, mixed_pattern] do
      {elapsed_us, res} = :timer.tc(fn -> scan.(pat, %{}) end)
      assert {:ok, %{"turns" => [%{"turn_seq" => 25}], "truncated" => false, "next_cursor" => nil}} = res
      assert elapsed_us < 500_000
    end

    # 3. Scan deadline exhaustion mid-batch MUST NEVER claim `truncated: false, next_cursor: nil`.
    with_scan_clock(fn ->
      set_tick_budget = fn n ->
        t = :atomics.new(1, [])
        Application.put_env(:symmetry_control, :archive_scan_budget_ms, n)
        Application.put_env(:symmetry_control, :archive_scan_clock, fn -> :atomics.add_get(t, 1, 1) end)
      end

      set_tick_budget.(5)

      assert {:ok, %{"turns" => [], "truncated" => true, "next_cursor" => "s:5"}} = scan.(lit_pattern, %{})

      Application.delete_env(:symmetry_control, :archive_scan_clock)
      Application.delete_env(:symmetry_control, :archive_scan_budget_ms)

      assert {:ok, %{"turns" => [%{"turn_seq" => 25}], "truncated" => false, "next_cursor" => nil}} =
               scan.(lit_pattern, %{"cursor" => "s:5"})

      Application.put_env(:symmetry_control, :archive_scan_budget_ms, 0)
      assert {:error, %{status: :request_timeout, code: "scan_timeout"}} = scan.(lit_pattern, %{})

      # 4. Unified s:<seq> pagination (6 matching turns, limit 3) survives deadline interruption without replay,
      #    and legacy numeric cursor "3" interrupted before consuming offset never emits "s:2" / replays 2..3.
      {:ok, %{"sessions" => [s6]}} =
        Ingest.ingest(
          ctx.instance_cred,
          body(ctx.instance, ctx.repository, [
            %{
              "native_session_id" => "p2-4-r9-#{System.unique_integer([:positive])}",
              "turns" => Enum.map(1..6, &turn(&1, "tok_r9 #{&1}"))
            }
          ])
        )

      scan6 =
        &Recall.execute(
          ctx.recall_credential,
          "symmetry_scan",
          Map.merge(%{"session_id" => s6["session_id"], "keyword_or_re2" => "tok_r9", "limit" => 3}, &1)
        )

      Application.delete_env(:symmetry_control, :archive_scan_clock)
      Application.delete_env(:symmetry_control, :archive_scan_budget_ms)
      assert {:ok, %{"turns" => p1, "truncated" => true, "next_cursor" => "s:4"}} = scan6.(%{})
      assert Enum.map(p1, & &1["turn_seq"]) == [1, 2, 3]

      set_tick_budget.(2)
      assert {:ok, %{"turns" => p2, "truncated" => true, "next_cursor" => "s:5"}} = scan6.(%{"cursor" => "s:4"})
      assert Enum.map(p2, & &1["turn_seq"]) == [4]

      set_tick_budget.(2)
      assert {:error, %{status: :request_timeout, code: "scan_timeout"}} = scan6.(%{"cursor" => "3"})

      Application.delete_env(:symmetry_control, :archive_scan_clock)
      Application.delete_env(:symmetry_control, :archive_scan_budget_ms)
      assert {:ok, %{"turns" => p3, "truncated" => false, "next_cursor" => nil}} = scan6.(%{"cursor" => "s:5"})
      assert Enum.map(p3, & &1["turn_seq"]) == [5, 6]
    end)
  end

  test "P2-5: PG ts_headline is sole FTS span authority (raft vs aircraft) and literal sentinel bytes cannot spoof spans",
       ctx do
    {:ok, _} =
      Ingest.ingest(
        ctx.instance_cred,
        body(ctx.instance, ctx.repository, [
          %{
            "native_session_id" => "p2-5-r5-#{System.unique_integer([:positive])}",
            "turns" => [
              turn(1, "aircraft flew over the raft near the dock"),
              turn(2, "prefix " <> <<0x1E>> <> "spoofed" <> <<0x1F>> <> " real raft target")
            ]
          }
        ])
      )

    assert {:ok, %{"turns" => hits}} =
             Recall.execute(ctx.recall_credential, "symmetry_search_turns", %{"query" => "raft"})

    assert length(hits) == 2

    aircraft_hit = Enum.find(hits, &String.contains?(&1["snippet"], "aircraft"))
    assert aircraft_hit
    assert [[s1, e1]] = aircraft_hit["spans"]
    highlighted_1 = String.slice(aircraft_hit["snippet"], s1, e1 - s1)
    assert String.downcase(highlighted_1) == "raft"
    # MUST NOT highlight bytes inside "aircraft" (indices 3..7)!
    assert s1 > 10

    spoof_hit = Enum.find(hits, &String.contains?(&1["snippet"], "spoofed"))
    assert spoof_hit
    assert [[s2, e2]] = spoof_hit["spans"]
    highlighted_2 = String.slice(spoof_hit["snippet"], s2, e2 - s2)
    assert String.downcase(highlighted_2) == "raft"
    refute String.contains?(spoof_hit["snippet"], <<0x1E>>)
    refute String.contains?(spoof_hit["snippet"], <<0x1F>>)
  end

  test "P2-6: synchronized opposite native-key vs UUID order (UUID_A < UUID_B, native_B < native_A) never deadlocks & remediation replays real receipt",
       ctx do
    # Force two sessions where Session A has UUID_A < UUID_B AND native_B < native_A!
    uuid_a = "00000000-0000-4000-8000-000000000001"
    uuid_b = "ffffffff-ffff-4fff-8fff-ffffffffffff"
    native_a = "zzz-session-a-#{System.unique_integer([:positive])}"
    native_b = "aaa-session-b-#{System.unique_integer([:positive])}"
    assert uuid_a < uuid_b
    assert native_b < native_a

    now = DateTime.truncate(DateTime.utc_now(), :microsecond)

    for {sid, native} <- [{uuid_a, native_a}, {uuid_b, native_b}] do
      Repo.query!(
        """
        INSERT INTO collected_sessions
          (id, instance_id, user_id, origin_kind, project_id, repository_id, harness_kind,
           native_session_id, current_incarnation_seq, origin, started_at, last_activity_at)
        VALUES ($1::uuid, $2::uuid, $3::uuid, 'human', $4::uuid, $5::uuid, 'claude_code', $6, 1, 'local_adhoc', $7, $7)
        """,
        [
          Ecto.UUID.dump!(sid),
          Ecto.UUID.dump!(ctx.instance.id),
          Ecto.UUID.dump!(ctx.user.id),
          Ecto.UUID.dump!(ctx.project.id),
          Ecto.UUID.dump!(ctx.repository.id),
          native,
          now
        ]
      )
    end

    # Seed one turn in each session so Quarantine locks turns + sessions [uuid_a, uuid_b].
    {:ok, seed_resp} =
      Ingest.ingest(
        ctx.instance_cred,
        body(ctx.instance, ctx.repository, [
          %{"native_session_id" => native_b, "turns" => [turn(1, "b turn 1")]},
          %{"native_session_id" => native_a, "turns" => [turn(1, "a turn 1")]}
        ])
      )

    t_ids = Enum.map(seed_resp["sessions"], fn s -> hd(s["turns"])["turn_id"] end)

    # Deterministic real-Quarantine vs reverse-order-Ingest lock-order witness:
    # 1. Connection 1 holds FOR UPDATE ONLY on session B (`uuid_a < uuid_b`,
    #    `native_b < native_a`).
    # 2. Connection 2 runs real `Quarantine.quarantine/2` on `[t_a, t_b]`:
    #    Quarantine acquires session A first (`NOWAIT` probe on A fails!) and
    #    blocks on Connection 1 holding session B.
    # 3. Connection 3 runs reverse-order `Ingest.ingest/2` targeting `[native_b, native_a]`:
    #    Ingest MUST block specifically on Connection 2 (Quarantine holding A!),
    #    proving BOTH Quarantine AND Ingest lock sessions in canonical ascending
    #    UUID order (`A` then `B`) regardless of native-key order!
    # 4. Connection 1 releases B -> BOTH real Quarantine and Ingest complete cleanly
    #    with zero deadlocks.
    parent = self()

    holder_task =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          {:ok, :released_b} =
            Repo.transaction(fn ->
              %{rows: [[holder_pid]]} = Repo.query!("SELECT pg_backend_pid()")

              # Step 1: Lock ONLY session B (`uuid_b`) — session A is intentionally unlocked!
              Repo.query!("SELECT id FROM collected_sessions WHERE id = $1::uuid FOR UPDATE", [Ecto.UUID.dump!(uuid_b)])
              send(parent, {:locked_only_b, self(), holder_pid})

              receive do
                {:release_b, ^parent} -> :ok
              after
                8_000 -> raise "timed out waiting for quarantine + ingest lock witness"
              end

              :released_b
            end)
        after
          Sandbox.checkin(Repo)
        end
      end)

    assert_receive {:locked_only_b, holder_pid_elixir, holder_pg_pid}, 3_000

    # Step 2: Start real Quarantine targeting both sessions A and B.
    quarantine_task =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          Quarantine.quarantine(ctx.user_credential, %{
            "schema_version" => "symmetry.v2.archive_quarantine_request",
            "turn_ids" => t_ids
          })
        after
          Sandbox.checkin(Repo)
        end
      end)

    # Wait until real Quarantine is blocked on holder_pg_pid (holding B), and record Quarantine's PG PID!
    assert eventually(fn -> blocked_pids_by(holder_pg_pid, "collected_sessions") != [] end)
    [quarantine_pg_pid] = blocked_pids_by(holder_pg_pid, "collected_sessions")

    # Verify Quarantine already holds session A (`FOR UPDATE NOWAIT` on A MUST fail with lock_not_available `55P03`)!
    assert_raise Postgrex.Error, ~r/lock_not_available|could not obtain lock/, fn ->
      Repo.transaction(fn ->
        Repo.query!(
          "SELECT id FROM collected_sessions WHERE id = $1::uuid FOR UPDATE NOWAIT",
          [Ecto.UUID.dump!(uuid_a)]
        )
      end)
    end

    # Step 3: Start reverse-order Ingest (`[native_b, native_a]`).
    ingest_task =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          Ingest.ingest(
            ctx.instance_cred,
            body(ctx.instance, ctx.repository, [
              %{"native_session_id" => native_b, "git_branch" => "b-updated", "turns" => [turn(2, "b turn 2")]},
              %{"native_session_id" => native_a, "git_branch" => "a-updated", "turns" => [turn(2, "a turn 2")]}
            ])
          )
        after
          Sandbox.checkin(Repo)
        end
      end)

    # Verify reverse-order Ingest is specifically blocked on `quarantine_pg_pid` (holding A!),
    # NOT on `holder_pg_pid` (holding B) — proving Ingest requests A before B!
    assert eventually(fn -> blocked_pids_by(quarantine_pg_pid, "collected_sessions") != [] end)
    assert blocked_pids_by(holder_pg_pid, "collected_sessions") == [quarantine_pg_pid]

    # Step 4: Release B and verify BOTH real Quarantine and reverse-order Ingest complete cleanly!
    send(holder_pid_elixir, {:release_b, parent})
    assert {:ok, :released_b} = Task.await(holder_task, 10_000)
    assert {:ok, %{"quarantined_turns" => 2}} = Task.await(quarantine_task, 10_000)
    assert {:ok, %{"sessions" => [out_b, out_a]}} = Task.await(ingest_task, 10_000)
    assert out_b["native_session_id"] == native_b
    assert out_a["native_session_id"] == native_a

    # P2-6 (Round 6): Existing non-null repository affinity MUST be preserved!
    # Ingesting turn 1 under repo A and turn 2 with the same native_session_id
    # under repo B of the SAME project MUST return {:error, :project_mismatch}.
    repo_b = repository(ctx.project, "org/r6-repo-b-#{System.unique_integer([:positive])}")
    affinity_native = "p2-6-repo-affinity-#{System.unique_integer([:positive])}"

    assert {:ok, %{"sessions" => [aff_sess]}} =
             Ingest.ingest(
               ctx.instance_cred,
               body(ctx.instance, ctx.repository, [
                 %{"native_session_id" => affinity_native, "turns" => [turn(1, "repo a turn 1")]}
               ])
             )

    assert {:error, :project_mismatch} =
             Ingest.ingest(
               ctx.instance_cred,
               body(ctx.instance, repo_b, [
                 %{"native_session_id" => affinity_native, "turns" => [turn(2, "repo b turn 2")]}
               ])
             )

    assert Repo.get!(SymmetryControl.Archive.CollectedSession, aff_sess["session_id"]).repository_id ==
             ctx.repository.id

    # Verify durable remediation receipt persistence & replay of non-zero revoked_lease_count!
    {:ok, enc} = Binary.dump("r5-lease-secret")
    cred_name = "R5_RECEIPT_CRED_#{System.unique_integer([:positive])}"

    [cred] =
      "team_credentials"
      |> Repo.insert_all(
        [
          %{
            team_id: Ecto.UUID.dump!(ctx.team.id),
            project_id: Ecto.UUID.dump!(ctx.project.id),
            name: cred_name,
            kind: "OPENAI_API_KEY",
            ciphertext: enc
          }
        ],
        returning: [:id]
      )
      |> elem(1)

    {:ok, workroom_id} = insert_test_workroom(ctx.project.id)
    {:ok, run_id} = insert_leased_run(workroom_id, ctx.instance.id, cred.id)

    {:ok, q_res} =
      Quarantine.quarantine(ctx.user_credential, %{
        "schema_version" => "symmetry.v2.archive_quarantine_request",
        "turn_ids" => [hd(out_b["turns"])["turn_id"]],
        "credential_names" => [cred_name]
      })

    assert q_res["rotation_flagged"] == true
    assert q_res["revoked_lease_count"] == 1

    # Replay the completed remediation row directly: MUST return revoked_lease_count: 1 (NOT 0)!
    %{rows: [[rem_id]]} =
      Repo.query!(
        "SELECT id::text FROM quarantine_remediations WHERE team_id = $1::uuid ORDER BY inserted_at DESC LIMIT 1",
        [Ecto.UUID.dump!(ctx.team.id)]
      )

    assert {:ok, replayed} = Quarantine.apply_remediation(rem_id)
    assert replayed.revoked_lease_count == 1
    assert replayed.flagged_count == 1
    assert Ecto.UUID.load!(cred.id) in replayed.credential_ids

    # Completed remediation receipt with legitimately empty flagged_credential_ids (`[]`)
    # MUST replay as empty (`[]`), NEVER falling back to planned `credential_ids`!
    empty_rem_id = Ecto.UUID.generate()

    Repo.query!(
      """
      INSERT INTO quarantine_remediations
        (id, team_id, affected_project_ids, turn_ids, credential_ids, status,
         flagged_credential_ids, revoked_lease_count, inserted_at, completed_at)
      VALUES ($1::uuid, $2::uuid, $3::uuid[], $4::uuid[], $5::uuid[], 'completed',
              '{}'::uuid[], 0, now(), now())
      """,
      [
        Ecto.UUID.dump!(empty_rem_id),
        Ecto.UUID.dump!(ctx.team.id),
        [Ecto.UUID.dump!(ctx.project.id)],
        [Ecto.UUID.dump!(hd(out_b["turns"])["turn_id"])],
        [cred.id]
      ]
    )

    assert {:ok, empty_replayed} = Quarantine.apply_remediation(empty_rem_id)
    assert empty_replayed == %{flagged_count: 0, credential_ids: [], revoked_lease_count: 0}
    _ = run_id
  end

  defp insert_test_workroom(project_id) do
    workroom =
      "workrooms"
      |> Repo.insert_all([%{project_id: Ecto.UUID.dump!(project_id)}], returning: [:id])
      |> elem(1)
      |> hd()

    {:ok, workroom.id}
  end

  defp insert_leased_run(workroom_id_bin, instance_id, cred_id_bin) do
    future = DateTime.shift(DateTime.utc_now(), minute: 15)
    claim_id = Ecto.UUID.generate()
    run_token = Token.random("sym_run_", 32)

    {1, [request]} =
      Repo.insert_all(
        "execution_requests",
        [
          %{
            workroom_id: workroom_id_bin,
            kind: "chat_turn",
            disposition: "wake",
            access_mode: "writer",
            cause_event_seq: System.unique_integer([:positive]),
            epoch_id: 0
          }
        ],
        returning: [:id]
      )

    {1, [run]} =
      Repo.insert_all(
        "runs",
        [
          %{
            execution_request_id: request.id,
            instance_id: Ecto.UUID.dump!(instance_id),
            generation: 1,
            claim_id: Ecto.UUID.dump!(claim_id),
            access_mode: "writer",
            state: "running"
          }
        ],
        returning: [:id]
      )

    Repo.insert_all("leases", [
      %{
        run_id: run.id,
        claim_id: Ecto.UUID.dump!(claim_id),
        lease_token_sha256: Token.hash(run_token),
        runtime_epoch: 0,
        expires_at: future
      }
    ])

    Repo.query!(
      "INSERT INTO team_credential_grants (run_id, team_credential_id, granted_at) VALUES ($1::uuid, $2::uuid, now())",
      [
        run.id,
        cred_id_bin
      ]
    )

    {:ok, Ecto.UUID.load!(run.id)}
  end

  defp waiting_on_lock?(marker) do
    %{rows: [[count]]} =
      Repo.query!(
        "SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query ILIKE '%' || $1 || '%'",
        [marker]
      )

    count > 0
  end

  defp blocked_pids_by(blocker_pg_pid, marker) do
    %{rows: rows} =
      Repo.query!(
        "SELECT pid FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query ILIKE '%' || $2 || '%' AND $1 = ANY(pg_blocking_pids(pid)) ORDER BY pid",
        [blocker_pg_pid, marker]
      )

    Enum.map(rows, fn [pid] -> pid end)
  end

  defp with_env(overrides, fun) do
    previous = Map.new(overrides, fn {k, _v} -> {k, System.get_env(k)} end)

    Enum.each(overrides, fn
      {k, nil} -> System.delete_env(k)
      {k, v} -> System.put_env(k, v)
    end)

    try do
      fun.()
    after
      Enum.each(previous, fn
        {k, nil} -> System.delete_env(k)
        {k, v} -> System.put_env(k, v)
      end)
    end
  end

  defp cleanup_project(project_id) do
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

  defp eventually(fun, attempts \\ 80)
  defp eventually(_fun, 0), do: false

  defp eventually(fun, attempts) do
    if fun.() do
      true
    else
      Process.sleep(25)
      eventually(fun, attempts - 1)
    end
  end

  defp with_scan_clock(fun) do
    prev_clock = Application.get_env(:symmetry_control, :archive_scan_clock)
    prev_budget = Application.get_env(:symmetry_control, :archive_scan_budget_ms)

    try do
      fun.()
    after
      if prev_clock,
        do: Application.put_env(:symmetry_control, :archive_scan_clock, prev_clock),
        else: Application.delete_env(:symmetry_control, :archive_scan_clock)

      if prev_budget,
        do: Application.put_env(:symmetry_control, :archive_scan_budget_ms, prev_budget),
        else: Application.delete_env(:symmetry_control, :archive_scan_budget_ms)
    end
  end
end
