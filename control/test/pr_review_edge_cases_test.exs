defmodule SymmetryControl.PrReviewEdgeCasesTest do
  use SymmetryControl.DataCase, async: false

  import Ecto.Query
  import Plug.Conn
  import SymmetryControl.AuthFixtures
  import SymmetryControl.AutomationFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.PrReview
  alias SymmetryControl.PrReview.Packet
  alias SymmetryControl.PrReview.Scrub
  alias SymmetryControl.PrReview.Worker
  alias SymmetryControl.Repo

  @base_oid "1111111111111111111111111111111111111111"
  @head_oid "2222222222222222222222222222222222222222"

  setup do
    previous = Application.get_env(:symmetry_control, :pr_review)
    on_exit(fn -> Application.put_env(:symmetry_control, :pr_review, previous) end)

    alice = user(%{"email" => "edge@example.com"})
    project = project()
    {poster, _token} = dedicated_poster(alice, "github", "symmetry-bot")
    {ado_poster, _ado_token} = dedicated_poster(alice, "azure_devops", "symmetry-bot@acme.com")
    repository = repository(project, %{full_name: "acme/widgets", external_id: "repo-gh-edge"})
    {trigger, _secret} = trigger(repository, %{subscription_id: "hook-edge"})

    %{alice: alice, project: project, poster: poster, ado_poster: ado_poster, repository: repository, trigger: trigger}
  end

  test "P1-09: 200 code files + 1 exportable doc stays within schema bounds, 200-status binary blob emits omitted marker, and GitHub 300-file Compare marks total_changed_files_unknown",
       ctx do
    ado_repo =
      repository(ctx.project, %{
        provider: "azure_devops",
        full_name: "acme/core/repo-ado-edge",
        external_id: "repo-ado-edge"
      })

    {ado_trig, _} =
      trigger(ado_repo, %{
        provider: "azure_devops",
        subscription_id: "ado-edge",
        organization: "acme",
        project_name: "core"
      })

    bin_srv =
      start_stub!(fn conn, _opts ->
        case {conn.method, conn.request_path} do
          {"GET", "/acme/core/_apis/git/repositories/repo-ado-edge/pullrequests/31"} ->
            json(conn, %{
              "pullRequestId" => 31,
              "status" => "active",
              "isDraft" => false,
              "sourceRefName" => "refs/heads/feature",
              "targetRefName" => "refs/heads/main",
              "title" => "ADO P1-09 binary",
              "description" => "desc",
              "createdBy" => %{"uniqueName" => "dev@acme.com"}
            })

          {"GET", "/acme/core/_apis/git/repositories/repo-ado-edge/refs"} ->
            filter = URI.decode_query(conn.query_string)["filter"]
            oid = if filter == "heads/feature", do: @head_oid, else: @base_oid
            ref = if filter == "heads/feature", do: "refs/heads/feature", else: "refs/heads/main"
            json(conn, %{"value" => [%{"name" => ref, "objectId" => oid}]})

          {"GET", "/acme/core/_apis/git/repositories/repo-ado-edge/pullRequests/31/iterations"} ->
            json(conn, %{
              "value" => [
                %{
                  "id" => 1,
                  "sourceRefCommit" => %{"commitId" => @head_oid},
                  "targetRefCommit" => %{"commitId" => @base_oid}
                }
              ]
            })

          {"GET", "/acme/core/_apis/git/repositories/repo-ado-edge/diffs/commits"} ->
            changes =
              [%{"changeType" => "edit", "item" => %{"path" => "/assets/logo.bin", "gitObjectType" => "blob"}}] ++
                for(
                  i <- 1..199,
                  do: %{"changeType" => "add", "item" => %{"path" => "/src/c#{i}.txt", "gitObjectType" => "blob"}}
                ) ++
                [%{"changeType" => "add", "item" => %{"path" => "/docs/guide.md", "gitObjectType" => "blob"}}]

            json(conn, %{"allChangesIncluded" => true, "changes" => changes})

          {"GET", "/acme/core/_apis/git/repositories/repo-ado-edge/items"} ->
            q = URI.decode_query(conn.query_string)

            if q["path"] == "/assets/logo.bin" do
              conn |> put_resp_content_type("application/octet-stream") |> send_resp(200, <<0, 1, 2, 3>>)
            else
              conn |> put_resp_content_type("text/plain") |> send_resp(200, "ok\n")
            end

          _ ->
            send_resp(conn, 404, "unexpected")
        end
      end)

    configure(
      exportable_to_pr_review: ["docs/guide.md"],
      providers: %{azure_devops: %{base_url: bin_srv, token: "ado-pat", organization: "acme", project: "core"}}
    )

    {:ok, {_k, req}} =
      Repo.transaction(fn ->
        PrReview.ingest_delivery!(
          %{
            provider: "azure_devops",
            pr_number: 31,
            base_oid: @base_oid,
            head_oid: @head_oid,
            is_draft: false,
            trigger_policy_rev: 1
          },
          ado_trig
        )
      end)

    assert {:ok, bin_packet} = Packet.build(req)
    assert bin_packet["files_truncated"] == true
    assert bin_packet["scanned_files"] == 200
    assert bin_packet["included_files"] <= bin_packet["scanned_files"]

    assert bin_packet["diff"] =~
             "diff --git a/assets/logo.bin b/assets/logo.bin\n--- a/assets/logo.bin\n+++ b/assets/logo.bin\n[binary/oversized blob omitted: binary]"

    gh300 =
      start_stub!(fn conn, _opts ->
        accept = conn |> get_req_header("accept") |> List.first()

        case {conn.method, conn.request_path, accept} do
          {"GET", "/repos/acme/widgets/pulls/12", _} ->
            json(conn, %{
              "head" => %{"sha" => @head_oid},
              "base" => %{"sha" => @base_oid, "repo" => %{"full_name" => "acme/widgets"}},
              "state" => "open",
              "draft" => false,
              "title" => "300",
              "body" => "b",
              "user" => %{"login" => "dev"}
            })

          {"GET", "/repos/acme/widgets/compare/" <> _, "application/vnd.github.v3.diff"} ->
            send_resp(conn, 200, "diff --git a/a.txt b/a.txt\n+hi\n")

          {"GET", "/repos/acme/widgets/compare/" <> _, _} ->
            files = for i <- 1..300, do: %{"filename" => "src/f#{i}.txt", "status" => "added"}
            json(conn, %{"base_commit" => %{"sha" => @base_oid}, "commits" => [%{"sha" => @head_oid}], "files" => files})

          {"GET", "/repos/acme/widgets/contents/" <> _, _} ->
            json(conn, %{"content" => Base.encode64("x\n")})

          _ ->
            send_resp(conn, 404, "unexpected")
        end
      end)

    configure(providers: %{github: %{base_url: gh300, token: "gh-tok"}})
    {_, gh_req} = ingest(ctx, %{pr_number: 12, head_oid: @head_oid})
    assert {:ok, gh_pkt} = Packet.build(gh_req)
    assert gh_pkt["files_truncated"] == true
    assert gh_pkt["total_changed_files_unknown"] == true
    refute Map.has_key?(gh_pkt, "total_changed_files")
    assert gh_pkt["scanned_files"] == 200
    assert gh_pkt["included_files"] == 200

    # P1-09 evidence: 200 includable text code files + 1 consented doc (201 total changed):
    # shared 200-entry scan window guarantees `included_files <= scanned_files == 200` and schema passes!
    gh201 =
      start_stub!(fn conn, _opts ->
        accept = conn |> get_req_header("accept") |> List.first()

        case {conn.method, conn.request_path, accept} do
          {"GET", "/repos/acme/widgets/pulls/13", _} ->
            json(conn, %{
              "head" => %{"sha" => @head_oid},
              "base" => %{"sha" => @base_oid, "repo" => %{"full_name" => "acme/widgets"}},
              "state" => "open",
              "draft" => false,
              "title" => "200 code + 1 doc",
              "body" => "b",
              "user" => %{"login" => "dev"}
            })

          {"GET", "/repos/acme/widgets/compare/" <> _, "application/vnd.github.v3.diff"} ->
            send_resp(conn, 200, "diff --git a/src/c1.txt b/src/c1.txt\n+hi\n")

          {"GET", "/repos/acme/widgets/compare/" <> _, _} ->
            files =
              for(i <- 1..200, do: %{"filename" => "src/c#{i}.txt", "status" => "added"}) ++
                [%{"filename" => "docs/guide.md", "status" => "added"}]

            json(conn, %{"base_commit" => %{"sha" => @base_oid}, "commits" => [%{"sha" => @head_oid}], "files" => files})

          {"GET", "/repos/acme/widgets/contents/" <> _, _} ->
            json(conn, %{"content" => Base.encode64("ok\n")})

          _ ->
            send_resp(conn, 404, "unexpected")
        end
      end)

    configure(
      exportable_to_pr_review: ["docs/guide.md"],
      providers: %{github: %{base_url: gh201, token: "gh-tok"}}
    )

    {_, gh201_req} = ingest(ctx, %{pr_number: 13, head_oid: @head_oid})
    assert {:ok, gh201_pkt} = Packet.build(gh201_req)
    assert gh201_pkt["files_truncated"] == true
    assert gh201_pkt["total_changed_files"] == 201
    assert gh201_pkt["scanned_files"] == 200
    assert gh201_pkt["included_files"] == 200
    assert gh201_pkt["included_files"] <= gh201_pkt["scanned_files"]
  end

  test "P1-10: mixed unified-diff YAML block scalar (context header + 1-space changed secret) is scrubbed on outbound loopback HTTP request",
       ctx do
    canary = "SUPER_SECRET_BLOCK_CANARY_98765"
    {:ok, captured_body} = Agent.start_link(fn -> nil end)

    gh_srv =
      start_stub!(fn conn, _opts ->
        accept = conn |> get_req_header("accept") |> List.first()

        case {conn.method, conn.request_path, accept} do
          {"GET", "/repos/acme/widgets/pulls/88", _} ->
            json(conn, %{
              "head" => %{"sha" => @head_oid},
              "base" => %{"sha" => @base_oid, "repo" => %{"full_name" => "acme/widgets"}},
              "state" => "open",
              "draft" => false,
              "title" => "YAML diff",
              "body" => "b",
              "user" => %{"login" => "dev"}
            })

          {"GET", "/repos/acme/widgets/compare/" <> _, "application/vnd.github.v3.diff"} ->
            diff =
              "diff --git a/cfg.yaml b/cfg.yaml\n--- a/cfg.yaml\n+++ b/cfg.yaml\n@@ -1,3 +1,3 @@\n api_key: |\n- old_val\n+ #{canary}\n"

            send_resp(conn, 200, diff)

          {"GET", "/repos/acme/widgets/compare/" <> _, _} ->
            json(conn, %{
              "base_commit" => %{"sha" => @base_oid},
              "commits" => [%{"sha" => @head_oid}],
              "files" => [%{"filename" => "cfg.yaml", "status" => "modified"}]
            })

          {"GET", "/repos/acme/widgets/contents/cfg.yaml", _} ->
            json(conn, %{"content" => Base.encode64("api_key: |\n #{canary}\n")})

          _ ->
            send_resp(conn, 404, "unexpected")
        end
      end)

    reviewer_srv =
      start_stub!(fn conn, _opts ->
        {:ok, raw, conn} = Plug.Conn.read_body(conn)
        Agent.update(captured_body, fn _ -> raw end)
        %{"messages" => [_sys, %{"content" => user_msg}]} = Jason.decode!(raw)
        [_, json_part] = Regex.run(~r/<exported-pr-packet>\n(.*)\n<\/exported-pr-packet>/s, user_msg)
        %{"packet_id" => pid} = Jason.decode!(json_part)

        json(conn, %{
          "output_text" =>
            Jason.encode!(%{
              "schema_version" => "symmetry.v2.pr_review_result",
              "packet_id" => pid,
              "summary_markdown" => "Clean.",
              "findings" => []
            })
        })
      end)

    configure(reviewer: reviewer_srv, providers: %{github: %{base_url: gh_srv, token: "gh-tok"}})
    {_, req} = ingest(ctx, %{pr_number: 88, head_oid: @head_oid})
    assert {:ok, reviewed} = PrReview.run_review(req.id)
    assert reviewed.state == "awaiting_poster"
    outbound = Agent.get(captured_body, & &1)
    assert is_binary(outbound)
    refute String.contains?(outbound, canary)
    assert String.contains?(outbound, "[REDACTED:SECRET]")

    # P1-10: Plain YAML with a `---` document separator followed by an indented block-scalar
    # credential MUST NOT be misclassified as a unified diff; secret is scrubbed and passes verify!
    yaml_canary = "PLAIN_YAML_DOC_MARKER_SECRET_4242"
    plain_yaml = "---\nservice: app\napi_key: |\n  #{yaml_canary}\nother: ok\n"
    scrubbed_yaml = Scrub.scrub_secrets(plain_yaml, mode: :plain)
    refute String.contains?(scrubbed_yaml, yaml_canary)
    assert :ok == Scrub.verify_safe_egress(scrubbed_yaml, mode: :plain)
    assert {:ok, scrubbed_map} = Scrub.scrub_structured(%{"content" => plain_yaml})
    refute String.contains?(scrubbed_map["content"], yaml_canary)
    assert :ok == Scrub.verify_safe_structured(scrubbed_map)
  end

  test "P2-02: stale attempt on the SAME Oban job ID NEVER overwrites a newer retry attempt", ctx do
    {_kind, req} = ingest(ctx, %{pr_number: 77, trigger_policy_rev: 1, head_oid: @head_oid})
    job_nonce = Ecto.UUID.generate()
    {:ok, job} = %{"request_id" => req.id, "job_nonce" => job_nonce} |> Worker.new() |> Repo.insert()
    attempt1_job = %{job | attempt: 1}
    attempt2_nonce = "#{job_nonce}:attempt:2"

    Repo.update_all(
      from(r in "pr_review_requests", where: r.id == type(^req.id, :binary_id)),
      set: [
        state: "review_dispatched",
        review_attempts: 2,
        attempt_nonce: attempt2_nonce,
        dispatched_at: DateTime.utc_now(),
        review_receipt: %{"oban_job_id" => job.id}
      ]
    )

    Application.put_env(:symmetry_control, :pr_review, enabled: false, endpoint: nil, api_key: nil, providers: %{})
    assert :ok = Worker.perform(attempt1_job)
    after_unqual = PrReview.get_request(req.id)
    assert after_unqual.state == "review_dispatched"
    assert after_unqual.attempt_nonce == attempt2_nonce

    Worker.handle_telemetry([:oban, :plugin, :stop], %{}, %{plugin: Oban.Lifeline, discarded_jobs: [attempt1_job]}, nil)
    assert PrReview.get_request(req.id).state == "review_dispatched"
    assert PrReview.get_request(req.id).attempt_nonce == attempt2_nonce

    Worker.handle_telemetry(
      [:oban, :plugin, :stop],
      %{},
      %{plugin: Oban.Lifeline, discarded_jobs: [%{job | attempt: 2}]},
      nil
    )

    assert PrReview.get_request(req.id).state == "waiting_for_human_runner"
  end

  test "P2-02: attempt 1 hits 503 (pending) -> disable qualification -> attempt 2 claims ownership and transitions to waiting_for_human_runner",
       ctx do
    srv_503 = start_stub!(fn conn, _opts -> send_resp(conn, 503, "upstream unavailable") end)
    configure(reviewer: srv_503, providers: %{github: %{base_url: srv_503, token: "gh-tok"}})

    {_kind, req} = ingest(ctx, %{pr_number: 78, trigger_policy_rev: 1, head_oid: @head_oid})
    job_nonce = Ecto.UUID.generate()
    {:ok, job} = %{"request_id" => req.id, "job_nonce" => job_nonce} |> Worker.new() |> Repo.insert()
    PrReview.bind_originating_job!(req.id, job.id, job_nonce)

    # Attempt 1 hits loopback HTTP 503 -> returns retryable error and leaves row `pending` with attempt 1's nonce.
    assert {:error, {:upstream_status, 503}} = Worker.perform(%{job | attempt: 1})
    after_a1 = PrReview.get_request(req.id)
    assert after_a1.state == "pending"
    assert after_a1.attempt_nonce == "#{job_nonce}:attempt:1"

    # Disable qualification, then run attempt 2 of the SAME Oban job -> MUST NOT stay stuck `pending`!
    Application.put_env(:symmetry_control, :pr_review, enabled: false, endpoint: nil, api_key: nil, providers: %{})
    assert :ok = Worker.perform(%{job | attempt: 2})
    after_a2 = PrReview.get_request(req.id)
    assert after_a2.state == "waiting_for_human_runner"
  end

  test "P2-02: paused older retry attempt CANNOT reclaim a newer active review_dispatched row via recover_stale", ctx do
    srv_ok = start_stub!(fn conn, _opts -> send_resp(conn, 503, "busy") end)
    configure(reviewer: srv_ok, providers: %{github: %{base_url: srv_ok, token: "gh-tok"}})

    {_kind, req} = ingest(ctx, %{pr_number: 79, trigger_policy_rev: 1, head_oid: @head_oid})
    job_nonce = Ecto.UUID.generate()
    {:ok, job} = %{"request_id" => req.id, "job_nonce" => job_nonce} |> Worker.new() |> Repo.insert()
    attempt3_nonce = "#{job_nonce}:attempt:3"

    Repo.update_all(
      from(r in "pr_review_requests", where: r.id == type(^req.id, :binary_id)),
      set: [
        state: "review_dispatched",
        review_attempts: 2,
        attempt_nonce: attempt3_nonce,
        dispatched_at: DateTime.utc_now(),
        review_receipt: %{"oban_job_id" => job.id}
      ]
    )

    # Attempt 2 (with recover_stale: true) is strictly older than attempt 3 -> MUST be skipped!
    assert :ok = Worker.perform(%{job | attempt: 2})
    after_stale = PrReview.get_request(req.id)
    assert after_stale.state == "review_dispatched"
    assert after_stale.attempt_nonce == attempt3_nonce
  end

  test "P2-02: 3 consecutive upstream 503s on qualified Azure unbound binding advance attempt witness and route cleanly to single human Inbox task on final discard",
       ctx do
    ado_repo =
      repository(ctx.project, %{
        provider: "azure_devops",
        full_name: "acme/core/repo-ado-503",
        external_id: "repo-ado-503"
      })

    {ado_trig, _} =
      trigger(ado_repo, %{
        provider: "azure_devops",
        subscription_id: "ado-sub-503",
        organization: "acme",
        project_name: "core"
      })

    srv_503 = start_stub!(fn conn, _opts -> send_resp(conn, 503, "azure upstream unavailable") end)

    configure(
      reviewer: srv_503,
      providers: %{azure_devops: %{base_url: srv_503, token: "pat", organization: "acme", project: "core"}}
    )

    # Ingest unbound Azure PR delivery while qualified (no head_oid/base_oid yet -> state: "unbound").
    {:ok, {:created, req}} =
      Repo.transaction(fn ->
        PrReview.ingest_delivery!(
          %{
            provider: "azure_devops",
            pr_number: 808,
            unbound: true,
            base_oid: nil,
            head_oid: nil,
            delivery_id: "ado-503-deliv-1",
            is_draft: false,
            trigger_policy_rev: 1
          },
          ado_trig
        )
      end)

    assert req.state == "unbound"
    assert is_nil(req.task_id)

    job_nonce = Ecto.UUID.generate()
    {:ok, job} = %{"request_id" => req.id, "job_nonce" => job_nonce} |> Worker.new() |> Repo.insert()
    PrReview.bind_originating_job!(req.id, job.id, job_nonce)

    # Attempts 1, 2, 3 all hit upstream 503 during live Azure binding -> nonce & review_attempts advance monotonically!
    for attempt <- 1..3 do
      assert {:error, {:upstream_status, 503}} = Worker.perform(%{job | attempt: attempt})
      cur = PrReview.get_request(req.id)
      assert cur.state == "unbound"
      assert cur.review_attempts == attempt
      assert cur.attempt_nonce == "#{job_nonce}:attempt:#{attempt}"

      if attempt == 1 do
        # P2-02: Replaying the SAME already-spent attempt 1 BEFORE budget exhaustion MUST be
        # rejected strictly by the monotonic comparator (review_attempts stays 1, never 2)!
        assert :ok = Worker.perform(%{job | attempt: 1})
        assert PrReview.get_request(req.id).review_attempts == 1
        assert PrReview.get_request(req.id).attempt_nonce == "#{job_nonce}:attempt:1"
      end
    end

    # Replaying an already-spent attempt (attempt 1 or 2 or 3) MUST be rejected strictly (never re-claimed)!
    assert :ok = Worker.perform(%{job | attempt: 2})
    assert PrReview.get_request(req.id).review_attempts == 3

    # Final-attempt discard telemetry (attempt 3 == max_attempts 3) matches advanced attempt:3 witness
    # and transitions cleanly to waiting_for_human_runner with ONE single human Inbox task!
    Worker.handle_telemetry(
      [:oban, :job, :exception],
      %{},
      %{job: %{job | attempt: 3, max_attempts: 3}},
      nil
    )

    settled = PrReview.get_request(req.id)
    assert settled.state == "waiting_for_human_runner"
    assert is_binary(settled.task_id)

    inbox_count =
      Repo.aggregate(
        from(i in "user_inbox_items",
          join: w in "workrooms",
          on: w.id == i.workroom_id,
          where:
            w.task_id == type(^settled.task_id, :binary_id) and
              i.user_id == type(^ctx.alice.id, :binary_id) and
              i.kind == "waiting_for_human_runner"
        ),
        :count
      )

    assert inbox_count == 1

    task_count =
      Repo.aggregate(
        from(t in "tasks",
          where:
            t.project_id == type(^ctx.project, :binary_id) and
              t.title == "External PR review: acme/core/repo-ado-503#808"
        ),
        :count
      )

    assert task_count == 1

    # Also verify sweep_exhausted_dispatches catches a stale exhausted `unbound` row!
    {:ok, {:created, req_sweep}} =
      Repo.transaction(fn ->
        PrReview.ingest_delivery!(
          %{
            provider: "azure_devops",
            pr_number: 809,
            unbound: true,
            base_oid: nil,
            head_oid: nil,
            delivery_id: "ado-503-deliv-2",
            is_draft: false,
            trigger_policy_rev: 1
          },
          ado_trig
        )
      end)

    stale_time = DateTime.shift(DateTime.utc_now(), minute: -10)

    Repo.update_all(
      from(r in "pr_review_requests", where: r.id == type(^req_sweep.id, :binary_id)),
      set: [review_attempts: 3, dispatched_at: stale_time]
    )

    assert PrReview.sweep_exhausted_dispatches() >= 1
    assert PrReview.get_request(req_sweep.id).state == "waiting_for_human_runner"

    # P2-02: Verify sweep_exhausted_dispatches ALSO recovers a `pending` request (even with
    # review_attempts < 3) whose originating Oban.Job row is already `discarded`, while NEVER
    # displacing a live `pending` request whose originating Oban.Job is still `available`!
    configure(
      reviewer: srv_503,
      providers: %{github: %{base_url: srv_503, token: "gh-tok"}}
    )

    {_k1, req_discarded_pending} = ingest(ctx, %{pr_number: 810, head_oid: @head_oid})
    {_k2, req_live_pending} = ingest(ctx, %{pr_number: 811, head_oid: @head_oid})
    assert req_discarded_pending.state == "pending"
    assert req_live_pending.state == "pending"
    nonce_disc = Ecto.UUID.generate()
    nonce_live = Ecto.UUID.generate()

    {:ok, discarded_job} =
      %{"request_id" => req_discarded_pending.id, "job_nonce" => nonce_disc}
      |> Worker.new()
      |> Repo.insert()

    {:ok, live_job} =
      %{"request_id" => req_live_pending.id, "job_nonce" => nonce_live}
      |> Worker.new()
      |> Repo.insert()

    PrReview.bind_originating_job!(req_discarded_pending.id, discarded_job.id, nonce_disc)
    PrReview.bind_originating_job!(req_live_pending.id, live_job.id, nonce_live)

    Repo.update_all(
      from(j in Oban.Job, where: j.id == ^discarded_job.id),
      set: [state: "discarded", discarded_at: DateTime.utc_now()]
    )

    assert PrReview.sweep_exhausted_dispatches() >= 1
    assert PrReview.get_request(req_discarded_pending.id).state == "waiting_for_human_runner"
    assert PrReview.get_request(req_live_pending.id).state == "pending"
  end

  test "R7-P2-01: GitHub 404 defers draft with bounded backoff instead of permanently superseding and never starves next draft",
       ctx do
    gh_srv =
      start_stub!(fn conn, _opts ->
        case {conn.method, conn.request_path} do
          {"GET", "/repos/acme/widgets/pulls/95"} ->
            send_resp(conn, 404, ~s({"message":"Not Found"}))

          {"GET", "/repos/acme/widgets/pulls/96"} ->
            json(conn, %{
              "head" => %{"sha" => @head_oid},
              "base" => %{"sha" => @base_oid, "repo" => %{"full_name" => "acme/widgets"}},
              "state" => "open",
              "draft" => false
            })

          _ ->
            send_resp(conn, 404, "unexpected")
        end
      end)

    configure(providers: %{github: %{base_url: gh_srv, token: "gh-tok"}})

    {_, req_404} = ingest(ctx, %{pr_number: 95, head_oid: @head_oid})
    {_, req_ok} = ingest(ctx, %{pr_number: 96, head_oid: @head_oid})

    for r <- [req_404, req_ok] do
      Repo.update_all(
        from(x in "pr_review_requests", where: x.id == type(^r.id, :binary_id)),
        set: [state: "awaiting_poster", review_body: "Symmetry automated review.", reviewed_head_oid: @head_oid]
      )
    end

    # GitHub 404 MUST NOT permanently supersede the draft; it stays `awaiting_poster` with future `defer_until`!
    assert {:error, :github_not_found_or_masked} = PrReview.admit(req_404.id, ctx.poster.id)
    deferred = PrReview.get_request(req_404.id)
    assert deferred.state == "awaiting_poster"
    assert deferred.defer_until
    assert DateTime.after?(deferred.defer_until, DateTime.utc_now())

    # Discovery MUST yield the queue head to PR #96 instead of starving behind deferred PR #95!
    poster_cred = %SymmetryControl.Accounts.Credential{kind: :instance_token, instance_id: ctx.poster.id}
    assert {:ok, pending} = PrReview.list_pending_for_poster(poster_cred, limit: 1)
    assert length(pending) == 1
    assert hd(pending)["id"] == req_ok.id
    assert {:ok, _sub, :admitted} = PrReview.admit(req_ok.id, ctx.poster.id)
  end

  test "R3-P1-01: missing Azure source ref (:source_ref_missing) and PR 404 (:pr_not_found) retire out of awaiting_poster",
       ctx do
    ado_repo =
      repository(ctx.project, %{provider: "azure_devops", full_name: "acme/core/repo-retire", external_id: "repo-retire"})

    {ado_trig, _} =
      trigger(ado_repo, %{
        provider: "azure_devops",
        subscription_id: "ado-retire",
        organization: "acme",
        project_name: "core"
      })

    srv =
      start_stub!(fn conn, _opts ->
        case {conn.method, conn.request_path} do
          {"GET", "/acme/core/_apis/git/repositories/repo-retire/pullrequests/91"} ->
            json(conn, %{
              "pullRequestId" => 91,
              "status" => "active",
              "isDraft" => false,
              "sourceRefName" => "refs/heads/deleted",
              "targetRefName" => "refs/heads/main"
            })

          {"GET", "/acme/core/_apis/git/repositories/repo-retire/refs"} ->
            json(conn, %{"value" => []})

          {"GET", "/acme/core/_apis/git/repositories/repo-retire/pullrequests/92"} ->
            send_resp(conn, 404, "not found")

          _ ->
            send_resp(conn, 404, "unexpected")
        end
      end)

    configure(providers: %{azure_devops: %{base_url: srv, token: "pat", organization: "acme", project: "core"}})

    for {pr_num, want_err} <- [{91, :source_ref_missing}, {92, :pr_not_found}] do
      {:ok, {_, r}} =
        Repo.transaction(fn ->
          PrReview.ingest_delivery!(
            %{
              provider: "azure_devops",
              pr_number: pr_num,
              base_oid: @base_oid,
              head_oid: @head_oid,
              is_draft: false,
              trigger_policy_rev: 1
            },
            ado_trig
          )
        end)

      Repo.update_all(
        from(x in "pr_review_requests", where: x.id == type(^r.id, :binary_id)),
        set: [state: "awaiting_poster", review_body: "Symmetry automated review.", reviewed_head_oid: @head_oid]
      )

      assert {:error, ^want_err} = PrReview.admit(r.id, ctx.ado_poster.id)
      assert PrReview.get_request(r.id).state == "superseded"
    end
  end

  defp ingest(ctx, overrides) do
    attrs =
      Map.merge(
        %{
          provider: "github",
          pr_number: 12,
          base_oid: @base_oid,
          head_oid: @head_oid,
          is_draft: false,
          trigger_policy_rev: 1
        },
        overrides
      )

    {:ok, result} = Repo.transaction(fn -> PrReview.ingest_delivery!(attrs, ctx.trigger) end)
    result
  end

  defp configure(opts) do
    Application.put_env(:symmetry_control, :pr_review,
      enabled: Keyword.has_key?(opts, :reviewer),
      endpoint: Keyword.get(opts, :reviewer),
      api_key: "review-key",
      exportable_to_pr_review: Keyword.get(opts, :exportable_to_pr_review, []),
      providers: Keyword.get(opts, :providers, %{})
    )
  end

  defp start_stub!(fun) do
    id = {:stub, System.unique_integer([:positive])}
    server = start_supervised!({Bandit, plug: fun, port: 0, ip: {127, 0, 0, 1}}, id: id)
    {:ok, {_addr, port}} = ThousandIsland.listener_info(server)
    "http://127.0.0.1:#{port}"
  end

  defp json(conn, payload) do
    conn |> put_resp_content_type("application/json") |> send_resp(200, Jason.encode!(payload))
  end
end
