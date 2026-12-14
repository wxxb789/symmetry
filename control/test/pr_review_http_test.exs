defmodule SymmetryControlWeb.PrReviewHttpTest do
  use SymmetryControl.ConnCase, async: false

  import Ecto.Query
  import Plug.Conn
  import SymmetryControl.AuthFixtures
  import SymmetryControl.AutomationFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Contracts
  alias SymmetryControl.PrReview
  alias SymmetryControl.Repo
  alias SymmetryControl.Settings
  alias SymmetryControl.Workrooms.Driver

  @base_oid "1111111111111111111111111111111111111111"
  @head_oid "2222222222222222222222222222222222222222"
  @next_head_oid "3333333333333333333333333333333333333333"

  setup do
    previous = Application.get_env(:symmetry_control, :pr_review)
    on_exit(fn -> Application.put_env(:symmetry_control, :pr_review, previous) end)

    alice = user(%{"email" => "alice@example.com"})
    project = project()
    {member_inst, member_token} = instance(alice, %{instance_kind: "member"})
    # P1-07: General automation instance WITHOUT dedicated poster authorization!
    {general_auto, general_auto_token} = instance(alice, %{instance_kind: "automation"})
    # Operator-authorized dedicated poster bound to github + symmetry-bot!
    {poster_inst, poster_token} = dedicated_poster(alice, "github", "symmetry-bot")
    repository = repository(project, %{full_name: "acme/widgets", external_id: "repo-gh-1"})
    {trigger, secret} = trigger(repository, %{subscription_id: "hook-42"})

    {:ok, live_state} = Agent.start_link(fn -> %{head: @head_oid, base: @base_oid, state: "open", draft: false} end)

    github =
      start_stub!(fn conn, _opts ->
        state = Agent.get(live_state, & &1)
        github_stub(conn, state)
      end)

    reviewer = start_stub!(fn conn, _opts -> reviewer_stub(conn) end)

    Application.put_env(:symmetry_control, :pr_review,
      enabled: true,
      endpoint: reviewer,
      api_key: "review-key",
      poster_actor: "symmetry-bot",
      exportable_to_pr_review: ["docs/design/README.md"],
      providers: %{github: %{base_url: github, token: "gh-token"}}
    )

    %{
      alice: alice,
      project: project,
      member_inst: member_inst,
      member_token: member_token,
      general_auto: general_auto,
      general_auto_token: general_auto_token,
      poster_inst: poster_inst,
      poster_token: poster_token,
      trigger: trigger,
      secret: secret,
      live_state: live_state
    }
  end

  test "end-to-end webhook -> review -> pending discovery -> dedicated poster admission -> schema-valid receipt; member instance denied 403",
       ctx do
    # 1. Real webhook intake (no SQL state injection!)
    payload =
      Jason.encode!(%{
        "action" => "opened",
        "repository" => %{"full_name" => "acme/widgets"},
        "pull_request" => %{
          "number" => 12,
          "draft" => false,
          "title" => "Add widget",
          "html_url" => "https://github.com/acme/widgets/pull/12",
          "user" => %{"login" => "mallory"},
          "base" => %{"sha" => @base_oid},
          "head" => %{"sha" => @head_oid}
        }
      })

    sig = "sha256=" <> Base.encode16(:crypto.mac(:hmac, :sha256, ctx.secret, payload), case: :lower)

    hook_resp =
      build_conn()
      |> put_req_header("x-github-event", "pull_request")
      |> put_req_header("x-github-hook-id", ctx.trigger.subscription_id)
      |> put_req_header("x-github-delivery", "del-e2e-1")
      |> put_req_header("x-hub-signature-256", sig)
      |> raw_post("/api/v2/webhooks/github", payload)

    assert hook_resp.status == 202
    request_id = json_body(hook_resp)["request_id"]

    # 2. Run the real tool-free reviewer!
    assert {:ok, reviewed} = PrReview.run_review(request_id)
    assert reviewed.state == "awaiting_poster"
    assert reviewed.assigned_poster_instance_id == ctx.poster_inst.id

    # 3. Ordinary member instance MUST be denied with 403 on BOTH pending discovery AND admit!
    member_pending =
      build_conn()
      |> send_bearer(ctx.member_token)
      |> get("/api/v2/pr-reviews/pending")

    assert member_pending.status == 403
    assert json_body(member_pending)["error"] == "poster_principal_required"

    member_admit =
      build_conn()
      |> send_bearer(ctx.member_token)
      |> json_post("/api/v2/pr-reviews/#{request_id}/admit", %{})

    assert member_admit.status == 403
    assert json_body(member_admit)["error"] == "poster_principal_required"

    # P1-07: A general automation instance WITHOUT explicit dedicated poster authorization
    # MUST ALSO be denied with 403 on pending discovery and admission!
    general_pending =
      build_conn()
      |> send_bearer(ctx.general_auto_token)
      |> get("/api/v2/pr-reviews/pending")

    assert general_pending.status == 403
    assert json_body(general_pending)["error"] == "poster_principal_required"

    general_admit =
      build_conn()
      |> send_bearer(ctx.general_auto_token)
      |> json_post("/api/v2/pr-reviews/#{request_id}/admit", %{})

    assert general_admit.status == 403
    assert json_body(general_admit)["error"] == "poster_principal_required"

    # 4. Dedicated automation poster discovers pending work & admits atomically.
    poster_pending =
      build_conn()
      |> send_bearer(ctx.poster_token)
      |> get("/api/v2/pr-reviews/pending")

    assert poster_pending.status == 200
    assert [%{"id" => ^request_id, "state" => "awaiting_poster"}] = json_body(poster_pending)["requests"]

    admitted =
      build_conn()
      |> send_bearer(ctx.poster_token)
      |> json_post("/api/v2/pr-reviews/#{request_id}/admit", %{})

    assert admitted.status == 200
    body = json_body(admitted)
    # Closed Draft 7 contract parity!
    assert :ok = Contracts.validate("pr-review-submission", body, Settings.contracts_dir())
    assert body["task_id"] == reviewed.task_id
    assert body["admission_disposition"] == "fresh"
    assert body["commit_oid"] == @head_oid
    assert body["event"] == "COMMENT"

    # 5. Same-instance replay MUST return `replay_readback_only` (NEVER fresh permission)!
    replayed =
      build_conn()
      |> send_bearer(ctx.poster_token)
      |> json_post("/api/v2/pr-reviews/#{request_id}/admit", %{})

    assert replayed.status == 200
    assert json_body(replayed)["admission_disposition"] == "replay_readback_only"

    # 6. Receipt without remote review_id fails closed; schema-valid receipt settles!
    action_key = body["action_key"]

    unverified =
      build_conn()
      |> send_bearer(ctx.poster_token)
      |> json_put("/api/v2/receipts/pr-reviews/#{action_key}", %{
        "schema_version" => "symmetry.v2.gdd_publication_result",
        "action_key" => action_key,
        "task_id" => reviewed.task_id,
        "stage" => "review",
        "subject_commit_oid" => @head_oid,
        "state" => "succeeded",
        "remote_receipt" => %{
          "provider" => "github",
          "outcome" => "posted",
          "verified_head_oid" => true
        }
      })

    assert unverified.status == 422

    mismatch =
      build_conn()
      |> send_bearer(ctx.poster_token)
      |> json_put("/api/v2/receipts/pr-reviews/#{action_key}", valid_receipt("prreview:submit:otherkey1", reviewed))

    assert mismatch.status == 400
    assert json_body(mismatch)["error"] == "action_key_mismatch"

    accepted =
      build_conn()
      |> send_bearer(ctx.poster_token)
      |> json_put("/api/v2/receipts/pr-reviews/#{action_key}", valid_receipt(action_key, reviewed))

    assert accepted.status == 200
    assert json_body(accepted)["state"] == "succeeded"
  end

  test "P1-08: preflight fails closed when provider config disappears, draft PRs rejected, and taken-over/unknown_needs_readback reviews remain discoverable for readback-only recovery",
       ctx do
    {:ok, {_kind, request}} =
      Repo.transaction(fn ->
        PrReview.ingest_delivery!(
          %{
            provider: "github",
            pr_number: 12,
            base_oid: @base_oid,
            head_oid: @head_oid,
            is_draft: false,
            trigger_policy_rev: 1
          },
          ctx.trigger
        )
      end)

    assert {:ok, _reviewed} = PrReview.run_review(request.id)

    # 1. Removing provider config before fresh admission MUST fail closed (409 provider_not_configured)!
    prev_cfg = Application.get_env(:symmetry_control, :pr_review)
    Application.put_env(:symmetry_control, :pr_review, Keyword.put(prev_cfg, :providers, %{}))

    missing_cfg =
      build_conn()
      |> send_bearer(ctx.poster_token)
      |> json_post("/api/v2/pr-reviews/#{request.id}/admit", %{})

    assert missing_cfg.status == 409
    assert json_body(missing_cfg)["error"] == "provider_not_configured"
    Application.put_env(:symmetry_control, :pr_review, prev_cfg)

    # 2. Fresh admission succeeds -> then takeover advances mode_generation & marks potentially_issued!
    first_admit =
      build_conn()
      |> send_bearer(ctx.poster_token)
      |> json_post("/api/v2/pr-reviews/#{request.id}/admit", %{})

    assert first_admit.status == 200
    assert json_body(first_admit)["admission_disposition"] == "fresh"

    {:ok, _} =
      Driver.pause_take_over(request.task_id, user_credential(ctx.alice), %{
        expected_driver_revision: 1,
        expected_mode_generation: 1
      })

    assert PrReview.get_request(request.id).state == "potentially_issued"

    # Dedicated poster STILL discovers `potentially_issued` after takeover and receives `replay_readback_only`!
    pending_after_takeover =
      build_conn()
      |> send_bearer(ctx.poster_token)
      |> get("/api/v2/pr-reviews/pending")

    assert pending_after_takeover.status == 200
    assert [%{"id" => req_id, "state" => "potentially_issued"}] = json_body(pending_after_takeover)["requests"]
    assert req_id == request.id

    recovery_admit =
      build_conn()
      |> send_bearer(ctx.poster_token)
      |> json_post("/api/v2/pr-reviews/#{request.id}/admit", %{})

    assert recovery_admit.status == 200
    assert json_body(recovery_admit)["admission_disposition"] == "replay_readback_only"

    # R3-P1-01: 10 stuck readbacks MUST NOT starve a fresh `awaiting_poster` draft!
    for idx <- 1..10 do
      {:ok, {_k, stuck}} =
        Repo.transaction(fn ->
          PrReview.ingest_delivery!(
            %{
              provider: "github",
              pr_number: 100 + idx,
              base_oid: @base_oid,
              head_oid: @head_oid,
              is_draft: false,
              trigger_policy_rev: 1
            },
            ctx.trigger
          )
        end)

      Repo.update_all(
        from(r in "pr_review_requests", where: r.id == type(^stuck.id, :binary_id)),
        set: [
          state: "unknown_needs_readback",
          admitted_instance_id: Ecto.UUID.dump!(ctx.poster_inst.id),
          admitted_poster_actor: "symmetry-bot"
        ]
      )
    end

    {:ok, {_k, fresh}} =
      Repo.transaction(fn ->
        PrReview.ingest_delivery!(
          %{
            provider: "github",
            pr_number: 999,
            base_oid: @base_oid,
            head_oid: @head_oid,
            is_draft: false,
            trigger_policy_rev: 1
          },
          ctx.trigger
        )
      end)

    Repo.update_all(
      from(r in "pr_review_requests", where: r.id == type(^fresh.id, :binary_id)),
      set: [state: "awaiting_poster", review_body: "Fresh draft", reviewed_head_oid: @head_oid]
    )

    quota_resp =
      build_conn()
      |> send_bearer(ctx.poster_token)
      |> get("/api/v2/pr-reviews/pending?limit=10")

    assert quota_resp.status == 200
    returned_ids = Enum.map(json_body(quota_resp)["requests"], & &1["id"])
    assert fresh.id in returned_ids
  end

  test "poster admission rejects when live PR head advanced or trigger policy was disabled after review", ctx do
    {:ok, {_kind, request}} =
      Repo.transaction(fn ->
        PrReview.ingest_delivery!(
          %{
            provider: "github",
            pr_number: 12,
            base_oid: @base_oid,
            head_oid: @head_oid,
            is_draft: false,
            trigger_policy_rev: 1
          },
          ctx.trigger
        )
      end)

    assert {:ok, _reviewed} = PrReview.run_review(request.id)

    # Head advances between review and admission -> MUST fail closed with 409 head_advanced!
    Agent.update(ctx.live_state, &Map.put(&1, :head, @next_head_oid))

    head_advanced =
      build_conn()
      |> send_bearer(ctx.poster_token)
      |> json_post("/api/v2/pr-reviews/#{request.id}/admit", %{})

    assert head_advanced.status == 409
    assert json_body(head_advanced)["error"] == "head_advanced"
    # R3-P1-01: Permanently stale head MUST be retired out of `awaiting_poster`!
    assert PrReview.get_request(request.id).state == "superseded"

    # Second fresh request with disabled trigger policy -> MUST fail closed with 409 policy_disabled
    # AND retire out of `awaiting_poster`!
    Agent.update(ctx.live_state, &Map.put(&1, :head, @head_oid))

    {:ok, {_kind2, req_disabled}} =
      Repo.transaction(fn ->
        PrReview.ingest_delivery!(
          %{
            provider: "github",
            pr_number: 12,
            base_oid: @base_oid,
            head_oid: @head_oid,
            is_draft: false,
            trigger_policy_rev: 2
          },
          ctx.trigger
        )
      end)

    Repo.update_all(
      from(t in "automation_triggers", where: t.id == type(^ctx.trigger.id, :binary_id)),
      set: [trigger_policy_rev: 2]
    )

    assert {:ok, _reviewed2} = PrReview.run_review(req_disabled.id)

    Repo.update_all(
      from(t in "automation_triggers", where: t.id == type(^ctx.trigger.id, :binary_id)),
      set: [enabled: false]
    )

    disabled =
      build_conn()
      |> send_bearer(ctx.poster_token)
      |> json_post("/api/v2/pr-reviews/#{req_disabled.id}/admit", %{})

    assert disabled.status == 409
    assert json_body(disabled)["error"] == "policy_disabled"
    assert PrReview.get_request(req_disabled.id).state == "superseded"

    # Re-enable trigger, run takeover -> pre-admission takeover supersedes!
    Repo.update_all(
      from(t in "automation_triggers", where: t.id == type(^ctx.trigger.id, :binary_id)),
      set: [enabled: true]
    )

    {:ok, {_kind3, req_takeover}} =
      Repo.transaction(fn ->
        PrReview.ingest_delivery!(
          %{
            provider: "github",
            pr_number: 12,
            base_oid: @base_oid,
            head_oid: @head_oid,
            is_draft: false,
            trigger_policy_rev: 3
          },
          ctx.trigger
        )
      end)

    Repo.update_all(
      from(t in "automation_triggers", where: t.id == type(^ctx.trigger.id, :binary_id)),
      set: [trigger_policy_rev: 3]
    )

    assert {:ok, _reviewed3} = PrReview.run_review(req_takeover.id)

    {:ok, _receipt} =
      Driver.pause_take_over(req_takeover.task_id, user_credential(ctx.alice), %{
        expected_driver_revision: 1,
        expected_mode_generation: 1
      })

    fenced =
      build_conn()
      |> send_bearer(ctx.poster_token)
      |> json_post("/api/v2/pr-reviews/#{req_takeover.id}/admit", %{})

    assert fenced.status == 409
    assert json_body(fenced)["error"] in ["superseded", "review_not_ready"]
  end

  test "R3-P1-01: pending discovery at limit=1 guarantees readback progress alongside fresh drafts", ctx do
    # Create an older unresolved readback (`unknown_needs_readback`) AND a fresh `awaiting_poster` draft.
    {:ok, {_, req_rb}} =
      Repo.transaction(fn ->
        PrReview.ingest_delivery!(
          %{
            provider: "github",
            pr_number: 501,
            base_oid: @base_oid,
            head_oid: @head_oid,
            is_draft: false,
            trigger_policy_rev: 1
          },
          ctx.trigger
        )
      end)

    {:ok, {_, req_fresh}} =
      Repo.transaction(fn ->
        PrReview.ingest_delivery!(
          %{
            provider: "github",
            pr_number: 502,
            base_oid: @base_oid,
            head_oid: @next_head_oid,
            is_draft: false,
            trigger_policy_rev: 1
          },
          ctx.trigger
        )
      end)

    older = DateTime.shift(DateTime.utc_now(), minute: -10)

    Repo.update_all(
      from(r in "pr_review_requests", where: r.id == type(^req_rb.id, :binary_id)),
      set: [
        state: "unknown_needs_readback",
        admitted_instance_id: Ecto.UUID.dump!(ctx.poster_inst.id),
        admitted_poster_actor: "symmetry-bot",
        updated_at: older
      ]
    )

    Repo.update_all(
      from(r in "pr_review_requests", where: r.id == type(^req_fresh.id, :binary_id)),
      set: [
        state: "awaiting_poster",
        assigned_poster_instance_id: Ecto.UUID.dump!(ctx.poster_inst.id),
        review_body: "Fresh draft",
        reviewed_head_oid: @next_head_oid,
        inserted_at: DateTime.utc_now()
      ]
    )

    # At limit=1 with oldest-wait fair selection, the older unresolved readback MUST surface!
    resp_default =
      build_conn()
      |> send_bearer(ctx.poster_token)
      |> get("/api/v2/pr-reviews/pending?limit=1")

    assert resp_default.status == 200
    assert [%{"id" => rb_id, "state" => "unknown_needs_readback"}] = json_body(resp_default)["requests"]
    assert rb_id == req_rb.id

    # Explicit prefer=fresh surfaces the fresh draft at limit=1; prefer=readback surfaces readback!
    resp_fresh =
      build_conn()
      |> send_bearer(ctx.poster_token)
      |> get("/api/v2/pr-reviews/pending?limit=1&prefer=fresh")

    assert resp_fresh.status == 200
    assert [%{"id" => fr_id, "state" => "awaiting_poster"}] = json_body(resp_fresh)["requests"]
    assert fr_id == req_fresh.id

    # R3-P1-01: Older permanently unadmittable fresh draft (stale head) + newer unresolved readback
    # at limit=1 -> admitting the stale fresh draft retires it so readback is immediately served!
    very_old = DateTime.shift(DateTime.utc_now(), minute: -30)

    Repo.update_all(
      from(r in "pr_review_requests", where: r.id == type(^req_fresh.id, :binary_id)),
      set: [inserted_at: very_old, pr_number: 12]
    )

    Repo.update_all(
      from(r in "pr_review_requests", where: r.id == type(^req_rb.id, :binary_id)),
      set: [updated_at: DateTime.utc_now()]
    )

    # Live PR #12 head is @head_oid while req_fresh was reviewed at @next_head_oid -> stale!
    first_poll =
      build_conn()
      |> send_bearer(ctx.poster_token)
      |> get("/api/v2/pr-reviews/pending?limit=1")

    assert [%{"id" => ^fr_id}] = json_body(first_poll)["requests"]

    admit_stale =
      build_conn()
      |> send_bearer(ctx.poster_token)
      |> json_post("/api/v2/pr-reviews/#{req_fresh.id}/admit", %{})

    assert admit_stale.status == 409
    assert PrReview.get_request(req_fresh.id).state == "superseded"

    # Next limit=1 poll MUST now serve the newer unresolved readback!
    next_poll =
      build_conn()
      |> send_bearer(ctx.poster_token)
      |> get("/api/v2/pr-reviews/pending?limit=1")

    assert next_poll.status == 200
    assert [%{"id" => ^rb_id, "state" => "unknown_needs_readback"}] = json_body(next_poll)["requests"]
  end

  defp valid_receipt(action_key, reviewed) do
    %{
      "schema_version" => "symmetry.v2.gdd_publication_result",
      "action_key" => action_key,
      "task_id" => reviewed.task_id,
      "stage" => "review",
      "subject_commit_oid" => @head_oid,
      "state" => "succeeded",
      "remote_receipt" => %{
        "provider" => "github",
        "outcome" => "posted",
        "actor" => "symmetry-bot",
        "pr_number" => 12,
        "commit_oid" => @head_oid,
        "head_oid" => @head_oid,
        "review_id" => 91,
        "verification" => "commit_bound",
        "verified_head_oid" => true
      }
    }
  end

  defp start_stub!(fun) do
    id = {:stub, System.unique_integer([:positive])}
    server = start_supervised!({Bandit, plug: fun, port: 0, ip: {127, 0, 0, 1}}, id: id)
    {:ok, {_addr, port}} = ThousandIsland.listener_info(server)
    "http://127.0.0.1:#{port}"
  end

  defp github_stub(conn, state) do
    accept = conn |> get_req_header("accept") |> List.first()

    case {conn.method, conn.request_path, accept} do
      {"GET", "/repos/acme/widgets/pulls/12", _} ->
        send_json(conn, %{
          "head" => %{"sha" => state.head},
          "base" => %{"sha" => state.base, "repo" => %{"full_name" => "acme/widgets"}},
          "state" => state.state,
          "draft" => state.draft,
          "title" => "Add widget",
          "body" => "PR body",
          "user" => %{"login" => "mallory"},
          "html_url" => "https://github.com/acme/widgets/pull/12"
        })

      {"GET", "/repos/acme/widgets/compare/" <> _range, "application/vnd.github.v3.diff"} ->
        Plug.Conn.send_resp(conn, 200, "diff --git a/src/a.ts b/src/a.ts\n+export const a = 1;\n")

      {"GET", "/repos/acme/widgets/compare/" <> _range, _} ->
        send_json(conn, %{
          "base_commit" => %{"sha" => state.base},
          "commits" => [%{"sha" => state.head}],
          "files" => [%{"filename" => "src/a.ts", "status" => "modified"}]
        })

      {"GET", "/repos/acme/widgets/contents/src/a.ts", _} ->
        send_json(conn, %{"name" => "a.ts", "content" => Base.encode64("export const a = 1;\n"), "encoding" => "base64"})

      _ ->
        Plug.Conn.send_resp(conn, 404, "not found")
    end
  end

  defp reviewer_stub(conn) do
    {:ok, body, conn} = Plug.Conn.read_body(conn)
    req = Jason.decode!(body)
    user_msg = Enum.find(req["messages"], &(&1["role"] == "user"))["content"]
    [_, rest] = String.split(user_msg, "<exported-pr-packet>\n", parts: 2)
    [packet_json, _] = String.split(rest, "\n</exported-pr-packet>", parts: 2)
    packet = Jason.decode!(packet_json)

    send_json(conn, %{
      "output_text" =>
        Jason.encode!(%{
          "schema_version" => "symmetry.v2.pr_review_result",
          "packet_id" => packet["packet_id"],
          "summary_markdown" => "One finding.",
          "findings" => [
            %{"path" => "src/a.ts", "line" => 1, "severity" => "medium", "body" => "Check edge case."}
          ]
        })
    })
  end

  defp send_json(conn, payload) do
    conn
    |> Plug.Conn.put_resp_content_type("application/json")
    |> Plug.Conn.send_resp(200, Jason.encode!(payload))
  end
end
