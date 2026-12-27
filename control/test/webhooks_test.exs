defmodule SymmetryControl.WebhooksTest do
  use SymmetryControl.ConnCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.AutomationFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Gdd
  alias SymmetryControl.Repo

  @base_oid "1111111111111111111111111111111111111111"
  @head_oid "2222222222222222222222222222222222222222"
  @synthetic_merge_oid "9999999999999999999999999999999999999999"

  setup do
    prev_review = Application.get_env(:symmetry_control, :pr_review)
    prev_hooks = Application.get_env(:symmetry_control, :webhooks)

    Application.put_env(:symmetry_control, :pr_review,
      enabled: false,
      endpoint: nil,
      api_key: nil,
      automation_actors: ["symmetry-bot"],
      providers: %{}
    )

    Application.put_env(:symmetry_control, :webhooks,
      trusted_proxies: ["127.0.0.1/32"],
      allow_insecure_loopback: false
    )

    on_exit(fn ->
      Application.put_env(:symmetry_control, :pr_review, prev_review)
      Application.put_env(:symmetry_control, :webhooks, prev_hooks)
    end)

    alice = user(%{"email" => "alice@example.com"})
    project = project()
    {poster, _poster_token} = dedicated_poster(alice, "github", "symmetry-bot")
    {ado_poster, _ado_poster_token} = dedicated_poster(alice, "azure_devops", "symmetry-bot@acme.com")
    repository = repository(project, %{full_name: "acme/widgets", external_id: "repo-gh-1"})
    {trigger, secret} = trigger(repository, %{subscription_id: "hook-42"})

    %{
      alice: alice,
      project: project,
      poster: poster,
      ado_poster: ado_poster,
      repository: repository,
      trigger: trigger,
      secret: secret
    }
  end

  test "a valid GitHub delivery records the delivery and enqueues one review job", ctx do
    enable_reviewer()
    body = Jason.encode!(github_payload())
    delivery = "delivery-1"

    conn =
      build_conn()
      |> github_headers(ctx, delivery, sign(ctx.secret, body))
      |> raw_post("/api/v2/webhooks/github", body)

    assert conn.status == 202
    response = json_body(conn)
    assert response["status"] == "accepted"
    assert is_binary(response["request_id"])

    assert delivery_count() == 1
    assert job_count() == 1

    request = Repo.one(from(r in "pr_review_requests", select: %{state: r.state, task_id: r.task_id}))
    assert request.state == "pending"

    task_state =
      Repo.one(from(t in "tasks", where: t.id == ^request.task_id, select: t.state))

    assert task_state == "pending"
  end

  test "an Oban unique lock miss rolls back ingestion so GitHub can redeliver", ctx do
    enable_reviewer()

    # Oban's manual test mode bypasses its advisory lock.
    supervisor = SymmetryControl.Supervisor
    assert :ok = Supervisor.terminate_child(supervisor, Oban)
    on_exit(fn -> assert {:ok, _pid} = Supervisor.restart_child(supervisor, Oban) end)

    start_supervised!({Oban, repo: Repo, queues: false, plugins: false, peer: false, stager: false})

    parent = self()

    lock_holder =
      Task.async(fn ->
        assert_receive {:hold_lock, changeset}, 5_000

        Sandbox.unboxed_run(Repo, fn ->
          Repo.transaction(fn ->
            assert {:ok, %Oban.Job{id: id, conflict?: false}} = Oban.insert(changeset)
            assert is_integer(id)
            send(parent, :lock_held)
            assert_receive :release_lock, 5_000
            Repo.rollback(:release_lock)
          end)
        end)
      end)

    handler = make_ref()

    :ok =
      :telemetry.attach(
        handler,
        [:oban, :engine, :insert_job, :start],
        fn _event, _measurements, %{changeset: changeset}, {owner, holder} ->
          if self() == owner do
            send(holder, {:hold_lock, changeset})
            assert_receive :lock_held, 5_000
          end
        end,
        {parent, lock_holder.pid}
      )

    body = Jason.encode!(github_payload())
    signature = sign(ctx.secret, body)
    delivery = "delivery-lock-miss"

    conn =
      try do
        build_conn()
        |> github_headers(ctx, delivery, signature)
        |> raw_post("/api/v2/webhooks/github", body)
      after
        :telemetry.detach(handler)
        send(lock_holder.pid, :release_lock)
      end

    assert Task.await(lock_holder) == {:error, :release_lock}
    assert conn.status == 500
    assert json_body(conn)["error"] == "enqueue_failed"
    assert delivery_count() == 0
    assert Repo.aggregate(from(r in "pr_review_requests"), :count) == 0
    assert Repo.aggregate(from(t in "tasks"), :count) == 0
    assert job_count() == 0

    redelivery =
      build_conn()
      |> github_headers(ctx, delivery, signature)
      |> raw_post("/api/v2/webhooks/github", body)

    assert redelivery.status == 202
    assert %{"status" => "accepted", "duplicate" => false, "request_id" => request_id} = json_body(redelivery)
    assert delivery_count() == 1
    assert job_count() == 1

    assert %Oban.Job{id: job_id, args: %{"request_id" => ^request_id, "job_nonce" => job_nonce}} =
             Repo.one(from(j in Oban.Job, where: j.queue == "pr_review"))

    assert %{
             state: "pending",
             attempt_nonce: attempt_nonce,
             review_receipt: %{"oban_job_id" => ^job_id, "attempt_reserved" => true}
           } = SymmetryControl.PrReview.get_request(request_id)

    assert attempt_nonce == "#{job_nonce}:attempt:1"
  end

  test "a tampered GitHub body is rejected before any durable write", ctx do
    body = Jason.encode!(github_payload())
    tampered = Jason.encode!(Map.put(github_payload(), "action", "closed"))

    conn =
      build_conn()
      |> github_headers(ctx, "delivery-tampered", sign(ctx.secret, body))
      |> raw_post("/api/v2/webhooks/github", tampered)

    assert conn.status == 401
    assert json_body(conn)["error"] == "invalid_signature"
    assert delivery_count() == 0
    assert job_count() == 0
  end

  test "duplicate delivery and duplicate semantic review produce one durable request and one job", ctx do
    enable_reviewer()
    body = Jason.encode!(github_payload())
    signature = sign(ctx.secret, body)

    first =
      build_conn()
      |> github_headers(ctx, "delivery-dup", signature)
      |> raw_post("/api/v2/webhooks/github", body)

    assert first.status == 202

    duplicate =
      build_conn()
      |> github_headers(ctx, "delivery-dup", signature)
      |> raw_post("/api/v2/webhooks/github", body)

    assert duplicate.status == 200
    assert json_body(duplicate)["duplicate"] == true
    assert delivery_count() == 1
    assert job_count() == 1

    semantic_duplicate =
      build_conn()
      |> github_headers(ctx, "delivery-other", signature)
      |> raw_post("/api/v2/webhooks/github", body)

    assert semantic_duplicate.status == 202
    assert Repo.aggregate(from(r in "pr_review_requests"), :count) == 1
    assert job_count() == 1
  end

  test "a GitHub payload for another repository is rejected", ctx do
    body = Jason.encode!(github_payload(%{"repository" => %{"full_name" => "evil/fork"}}))

    conn =
      build_conn()
      |> github_headers(ctx, "delivery-wrong-repo", sign(ctx.secret, body))
      |> raw_post("/api/v2/webhooks/github", body)

    assert conn.status == 403
    assert json_body(conn)["error"] == "repository_mismatch"
  end

  test "Azure DevOps Service Hook enforces HTTPS, accepts documented integer notificationId & direct resource shape, fails closed on missing/wrong org, and never uses lastMergeCommit as base",
       ctx do
    repository =
      repository(ctx.project, %{
        provider: "azure_devops",
        full_name: "acme/project/repo",
        external_id: "repo-ado-1"
      })

    {ado_trigger, ado_secret} =
      trigger(repository, %{
        provider: "azure_devops",
        subscription_id: "ado-sub-1",
        organization: "acme",
        project_name: "project"
      })

    body = Jason.encode!(azure_documented_payload(ado_trigger.subscription_id, 42))
    authorization = "Basic " <> Base.encode64("hook:" <> ado_secret)

    # 1. Plain HTTP without trusted HTTPS proxy OR from untrusted proxy peer MUST be rejected (426)!
    insecure =
      build_conn()
      |> put_req_header("authorization", authorization)
      |> raw_post("/api/v2/webhooks/azure-devops", body)

    assert insecure.status == 426
    assert json_body(insecure)["error"] == "https_required"
    assert delivery_count() == 0

    # Untrusted peer spoofing x-forwarded-proto: https MUST be rejected!
    spoofed_proxy =
      %{build_conn() | remote_ip: {203, 0, 113, 9}}
      |> put_req_header("x-forwarded-proto", "https")
      |> put_req_header("authorization", authorization)
      |> raw_post("/api/v2/webhooks/azure-devops", body)

    assert spoofed_proxy.status == 426
    assert json_body(spoofed_proxy)["error"] == "https_required"

    # Loose legacy org prefix spoofing (`acme.evil.visualstudio.com`) MUST fail closed (403)!
    spoofed_legacy_org =
      put_in(
        azure_documented_payload(ado_trigger.subscription_id, 41),
        ["resource", "repository", "remoteUrl"],
        "https://acme.evil.visualstudio.com/project/_git/repo"
      )

    spoofed_org_resp =
      build_conn()
      |> put_req_header("x-forwarded-proto", "https")
      |> put_req_header("authorization", authorization)
      |> raw_post("/api/v2/webhooks/azure-devops", Jason.encode!(spoofed_legacy_org))

    assert spoofed_org_resp.status == 403
    assert json_body(spoofed_org_resp)["error"] == "repository_mismatch"

    # 2. Missing repository URL -> MUST fail closed with 403 repository_mismatch!
    missing_url_payload =
      ado_trigger.subscription_id
      |> azure_documented_payload(43)
      |> update_in(["resource", "repository"], &Map.delete(&1, "remoteUrl"))

    missing_url =
      build_conn()
      |> put_req_header("x-forwarded-proto", "https")
      |> put_req_header("authorization", authorization)
      |> raw_post("/api/v2/webhooks/azure-devops", Jason.encode!(missing_url_payload))

    assert missing_url.status == 403
    assert json_body(missing_url)["error"] == "repository_mismatch"

    # 3. Wrong organization URL -> MUST fail closed with 403 repository_mismatch!
    wrong_org_payload =
      put_in(
        azure_documented_payload(ado_trigger.subscription_id, 44),
        ["resource", "repository", "remoteUrl"],
        "https://dev.azure.com/evil-org/project/_git/repo"
      )

    wrong_org =
      build_conn()
      |> put_req_header("x-forwarded-proto", "https")
      |> put_req_header("authorization", authorization)
      |> raw_post("/api/v2/webhooks/azure-devops", Jason.encode!(wrong_org_payload))

    assert wrong_org.status == 403
    assert json_body(wrong_org)["error"] == "repository_mismatch"

    # 4. Valid HTTPS + integer notificationId + documented direct resource fields accepted
    #    as UNBOUND (P1-11: does NOT bind webhook lastMerge*Commit before authenticated API read)!
    conn =
      build_conn()
      |> put_req_header("x-forwarded-proto", "https")
      |> put_req_header("authorization", authorization)
      |> raw_post("/api/v2/webhooks/azure-devops", body)

    assert conn.status == 202
    resp = json_body(conn)
    assert resp["provider"] == "azure_devops"
    assert resp["delivery_id"] == "42"
    assert delivery_count() == 1

    # P1-11: Azure webhook intake stores an unbound trigger without freezing lastMerge*Commit!
    stored =
      Repo.one(
        from(r in "pr_review_requests",
          where: r.id == type(^resp["request_id"], :binary_id),
          select: %{state: r.state, base_oid: r.base_oid, head_oid: r.head_oid, source_ref_name: r.source_ref_name}
        )
      )

    assert stored == %{
             state: "waiting_for_human_runner",
             base_oid: nil,
             head_oid: nil,
             source_ref_name: "refs/heads/feature"
           }

    # 5. Exact duplicate integer notificationId is deduplicated idempotently.
    duplicate =
      build_conn()
      |> put_req_header("x-forwarded-proto", "https")
      |> put_req_header("authorization", authorization)
      |> raw_post("/api/v2/webhooks/azure-devops", body)

    assert duplicate.status == 200
    assert delivery_count() == 1

    # 6. Bad Basic password is rejected 401.
    bad_password =
      build_conn()
      |> put_req_header("x-forwarded-proto", "https")
      |> put_req_header("authorization", "Basic " <> Base.encode64("hook:wrong"))
      |> raw_post("/api/v2/webhooks/azure-devops", Jason.encode!(azure_documented_payload("ado-sub-1", 45)))

    assert bad_password.status == 401
    assert delivery_count() == 1
  end

  test "self-authored suppression requires BOTH a recorded publish action_key AND configured automation actor", ctx do
    enable_reviewer()

    # Create a real persisted publish intent to record its canonical action_key.
    {host, _host_token} = instance(ctx.alice)

    pub_task =
      task(ctx.project, ctx.alice, %{execution_mode: "gdd", mode_generation: 1, host_instance_id: host.id})

    policy = :binary.copy(<<5>>, 32)
    bundle_id = bundle_revision()

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^pub_task, :binary_id)),
      set: [check_policy_sha256: policy, active_bundle_revision_id: Ecto.UUID.dump!(bundle_id)]
    )

    {:ok, intent, :created} =
      Gdd.create_intent(
        %{
          task_id: pub_task,
          mode_generation: 1,
          stage: "publish",
          subject_commit_oid: @head_oid,
          contract_rev: 1,
          check_policy_sha256: policy,
          bundle_revision_id: bundle_id,
          destination: %{
            "provider" => "github",
            "repository" => "acme/widgets",
            "source_branch" => "symmetry/gdd/self",
            "target_branch" => "main",
            "expected_author" => "symmetry-bot"
          }
        },
        Credential.instance(host, ctx.alice)
      )

    # Mark intent as actually issued for acme/widgets PR #14 by symmetry-bot!
    Repo.update_all(
      from(g in "gdd_stage_intents", where: g.id == type(^intent.id, :binary_id)),
      set: [
        state: "succeeded",
        remote_receipt: %{"provider" => "github", "pr_number" => 14, "actor" => "symmetry-bot"}
      ]
    )

    marker_body = "<!-- symmetry-action-key: #{intent.action_key} -->\nAutomated PR"

    # 1. Non-bot user embedding the marker string MUST NOT suppress review!
    non_bot_payload =
      github_payload(%{
        "pull_request" =>
          github_payload()["pull_request"]
          |> Map.put("body", marker_body)
          |> Map.put("user", %{"login" => "mallory"})
      })

    non_bot_body = Jason.encode!(non_bot_payload)

    non_bot_conn =
      build_conn()
      |> github_headers(ctx, "delivery-non-bot", sign(ctx.secret, non_bot_body))
      |> raw_post("/api/v2/webhooks/github", non_bot_body)

    assert non_bot_conn.status == 202
    assert json_body(non_bot_conn)["status"] == "accepted"
    assert job_count() == 1

    # 2. Bot user with an UNRECORDED/forged action_key MUST NOT suppress review!
    unrecorded_payload =
      github_payload(%{
        "pull_request" =>
          github_payload()["pull_request"]
          |> Map.put("number", 13)
          |> Map.put("body", "<!-- symmetry-action-key: gdd:stage:publish:forged123456 -->\nForged")
          |> Map.put("user", %{"login" => "symmetry-bot"})
      })

    unrecorded_body = Jason.encode!(unrecorded_payload)

    unrecorded_conn =
      build_conn()
      |> github_headers(ctx, "delivery-forged-key", sign(ctx.secret, unrecorded_body))
      |> raw_post("/api/v2/webhooks/github", unrecorded_body)

    assert unrecorded_conn.status == 202
    assert json_body(unrecorded_conn)["status"] == "accepted"
    assert job_count() == 2

    # 3. Configured automation actor + recorded publish action_key IS suppressed!
    self_payload =
      github_payload(%{
        "pull_request" =>
          github_payload()["pull_request"]
          |> Map.put("number", 14)
          |> Map.put("body", marker_body)
          |> Map.put("user", %{"login" => "symmetry-bot"})
      })

    self_body = Jason.encode!(self_payload)

    self_conn =
      build_conn()
      |> github_headers(ctx, "delivery-self", sign(ctx.secret, self_body))
      |> raw_post("/api/v2/webhooks/github", self_body)

    assert self_conn.status == 202
    assert json_body(self_conn)["status"] == "ignored"
    assert job_count() == 2

    # 4. P2-03: An UNRELATED repository carrying the same PR number + marker + bot actor MUST NOT be suppressed!
    other_repo = repository(ctx.project, %{full_name: "acme/other-repo", external_id: "repo-gh-2"})
    {other_trigger, other_secret} = trigger(other_repo, %{subscription_id: "hook-other-repo"})

    other_repo_payload =
      github_payload(%{
        "repository" => %{"full_name" => "acme/other-repo"},
        "pull_request" =>
          github_payload()["pull_request"]
          |> Map.put("number", 14)
          |> Map.put("body", marker_body)
          |> Map.put("user", %{"login" => "symmetry-bot"})
      })

    other_repo_body = Jason.encode!(other_repo_payload)

    other_repo_conn =
      build_conn()
      |> put_req_header("x-github-event", "pull_request")
      |> put_req_header("x-github-hook-id", other_trigger.subscription_id)
      |> put_req_header("x-github-delivery", "delivery-other-repo-same-pr")
      |> put_req_header("x-hub-signature-256", sign(other_secret, other_repo_body))
      |> raw_post("/api/v2/webhooks/github", other_repo_body)

    assert other_repo_conn.status == 202
    assert json_body(other_repo_conn)["status"] == "accepted"
    assert job_count() == 3

    # 5. P2-03: A recorded publish receipt LACKING an observed `actor` MUST NOT suppress
    #    the webhook by falling back to `destination.expected_author`!
    Repo.update_all(
      from(g in "gdd_stage_intents", where: g.id == type(^intent.id, :binary_id)),
      set: [remote_receipt: %{"provider" => "github", "pr_number" => 14}]
    )

    no_actor_conn =
      build_conn()
      |> github_headers(ctx, "delivery-no-observed-actor", sign(ctx.secret, self_body))
      |> raw_post("/api/v2/webhooks/github", self_body)

    assert no_actor_conn.status == 202
    assert json_body(no_actor_conn)["status"] == "accepted"
    assert job_count() == 4
  end

  test "P1-11: two distinct Azure notificationId deliveries for the same PR while unqualified coalesce into ONE Inbox Task",
       ctx do
    repository =
      repository(ctx.project, %{
        provider: "azure_devops",
        full_name: "acme/project/repo",
        external_id: "repo-ado-coalesce"
      })

    {ado_trigger, ado_secret} =
      trigger(repository, %{
        provider: "azure_devops",
        subscription_id: "ado-sub-coalesce",
        organization: "acme",
        project_name: "project"
      })

    authorization = "Basic " <> Base.encode64("hook:" <> ado_secret)

    payload1 =
      ado_trigger.subscription_id
      |> azure_documented_payload(1001)
      |> put_in(["resource", "repository", "id"], "repo-ado-coalesce")

    payload2 =
      ado_trigger.subscription_id
      |> azure_documented_payload(1002)
      |> put_in(["resource", "repository", "id"], "repo-ado-coalesce")

    c1 =
      build_conn()
      |> put_req_header("x-forwarded-proto", "https")
      |> put_req_header("authorization", authorization)
      |> raw_post("/api/v2/webhooks/azure-devops", Jason.encode!(payload1))

    c2 =
      build_conn()
      |> put_req_header("x-forwarded-proto", "https")
      |> put_req_header("authorization", authorization)
      |> raw_post("/api/v2/webhooks/azure-devops", Jason.encode!(payload2))

    assert c1.status == 202
    assert c2.status == 202
    assert json_body(c1)["request_id"] == json_body(c2)["request_id"]
    assert json_body(c2)["duplicate"] == true

    # Exactly ONE Inbox Task & ONE Workroom created for both distinct Azure notificationIds!
    assert Repo.aggregate(from(t in "tasks", where: t.project_id == type(^ctx.project, :binary_id)), :count) == 1
    assert Repo.aggregate(from(i in "user_inbox_items", where: i.user_id == type(^ctx.alice.id, :binary_id)), :count) == 1
  end

  test "P1-11: two Azure deliveries ingested while qualified, then qualification disabled before binding, coalesce into ONE Inbox Task",
       ctx do
    Application.put_env(:symmetry_control, :pr_review,
      enabled: true,
      endpoint: "http://127.0.0.1:9/review",
      api_key: "review-key",
      automation_actors: ["symmetry-bot@acme.com"],
      providers: %{
        azure_devops: %{base_url: "http://127.0.0.1:9", token: "ado-pat", organization: "acme", project: "project"}
      }
    )

    repository =
      repository(ctx.project, %{
        provider: "azure_devops",
        full_name: "acme/project/repo-q-then-unq",
        external_id: "repo-ado-q-then-unq"
      })

    {ado_trigger, ado_secret} =
      trigger(repository, %{
        provider: "azure_devops",
        subscription_id: "ado-sub-q-then-unq",
        organization: "acme",
        project_name: "project"
      })

    authorization = "Basic " <> Base.encode64("hook:" <> ado_secret)

    p1 =
      ado_trigger.subscription_id
      |> azure_documented_payload(2001)
      |> put_in(["resource", "repository", "id"], "repo-ado-q-then-unq")

    p2 =
      ado_trigger.subscription_id
      |> azure_documented_payload(2002)
      |> put_in(["resource", "repository", "id"], "repo-ado-q-then-unq")

    c1 =
      build_conn()
      |> put_req_header("x-forwarded-proto", "https")
      |> put_req_header("authorization", authorization)
      |> raw_post("/api/v2/webhooks/azure-devops", Jason.encode!(p1))

    c2 =
      build_conn()
      |> put_req_header("x-forwarded-proto", "https")
      |> put_req_header("authorization", authorization)
      |> raw_post("/api/v2/webhooks/azure-devops", Jason.encode!(p2))

    assert c1.status == 202
    assert c2.status == 202
    req1_id = json_body(c1)["request_id"]
    req2_id = json_body(c2)["request_id"]
    assert req1_id != req2_id

    # Disable qualification BEFORE the two unbound jobs run!
    Application.put_env(:symmetry_control, :pr_review, enabled: false, endpoint: nil, api_key: nil, providers: %{})

    # Scope to the two deliveries under test: unboxed archive/dreaming suites commit
    # unrelated `dreaming` jobs into the shared table, so a global count would flake.
    jobs =
      Repo.all(
        from(j in Oban.Job,
          where: j.queue == "pr_review" and j.args["request_id"] in ^[req1_id, req2_id],
          order_by: [asc: j.id]
        )
      )

    assert length(jobs) == 2
    assert Enum.sort(Enum.map(jobs, & &1.args["request_id"])) == Enum.sort([req1_id, req2_id])

    for job <- jobs do
      assert :ok = SymmetryControl.PrReview.Worker.perform(job)
    end

    # MUST produce exactly ONE Inbox Task & ONE Inbox Item across both unbound deliveries!
    assert Repo.aggregate(from(t in "tasks", where: t.project_id == type(^ctx.project, :binary_id)), :count) == 1
    assert Repo.aggregate(from(i in "user_inbox_items", where: i.user_id == type(^ctx.alice.id, :binary_id)), :count) == 1
  end

  test "P1-07: Azure self-authored PR suppression matches GUID automation actor even when uniqueName is also present",
       ctx do
    guid_actor = "a1b2c3d4-e5f6-4700-8000-000000000099"
    policy = :binary.copy(<<7>>, 32)
    bundle_id = bundle_revision()

    Application.put_env(:symmetry_control, :pr_review,
      enabled: false,
      endpoint: nil,
      api_key: nil,
      automation_actors: [guid_actor],
      providers: %{}
    )

    ado_repo =
      repository(ctx.project, %{
        provider: "azure_devops",
        full_name: "acme/project/repo-guid",
        external_id: "repo-ado-guid"
      })

    {ado_trigger, ado_secret} =
      trigger(ado_repo, %{
        provider: "azure_devops",
        subscription_id: "ado-sub-guid",
        organization: "acme",
        project_name: "project"
      })

    t = task(ctx.project, ctx.alice, %{execution_mode: "trigger", mode_generation: 1})

    Repo.update_all(
      from(x in "tasks", where: x.id == type(^t, :binary_id)),
      set: [check_policy_sha256: policy, active_bundle_revision_id: Ecto.UUID.dump!(bundle_id)]
    )

    room = workroom(ctx.project, %{task_id: t})
    {inst, _tok} = instance(ctx.alice)

    pub_run =
      run(inst, ctx.alice, room, %{task_id: t, kind: "external_effect", disposition: "stage", access_mode: "readonly"})

    Repo.update_all(from(e in "execution_requests", where: e.id == type(^pub_run.request_id, :binary_id)),
      set: [stage: "publish"]
    )

    Repo.update_all(from(r in "runs", where: r.id == type(^pub_run.run_id, :binary_id)),
      set: [subject_commit_oid: @head_oid, bundle_revision_id: Ecto.UUID.dump!(bundle_id)]
    )

    {:ok, intent, :created} =
      Gdd.create_intent(
        %{
          task_id: t,
          mode_generation: 1,
          stage: "publish",
          subject_commit_oid: @head_oid,
          contract_rev: 1,
          check_policy_sha256: policy,
          bundle_revision_id: bundle_id,
          destination: %{
            "provider" => "azure_devops",
            "organization" => "acme",
            "project" => "project",
            "repository_id" => "repo-ado-guid",
            "source_branch" => "symmetry/gdd/guid",
            "target_branch" => "main",
            "expected_author" => guid_actor
          }
        },
        Credential.instance(inst, ctx.alice)
      )

    {:ok, _, :admitted} =
      Gdd.admit_intent(intent.id, inst.id, pub_run.run_id,
        fence: %{claim_id: pub_run.claim_id, generation: pub_run.generation, runtime_epoch: 0}
      )

    {:ok, _, :accepted} =
      record_intent_receipt(intent.id, inst.id, "succeeded", %{
        "provider" => "azure_devops",
        "outcome" => "created",
        "pr_number" => 7,
        "head_oid" => @head_oid,
        "source_ref" => "refs/heads/symmetry/gdd/guid",
        "base_ref" => "refs/heads/main",
        "actor" => guid_actor,
        "verified_source_ref" => true
      })

    payload =
      ado_trigger.subscription_id
      |> azure_documented_payload(9001)
      |> put_in(["resource", "repository", "id"], "repo-ado-guid")
      |> put_in(["resource", "description"], "<!-- symmetry-action-key: #{intent.action_key} -->\nAuto PR")
      |> put_in(["resource", "createdBy"], %{"uniqueName" => "bot-upn@acme.com", "id" => guid_actor})

    auth = "Basic " <> Base.encode64("hook:" <> ado_secret)

    conn =
      build_conn()
      |> put_req_header("x-forwarded-proto", "https")
      |> put_req_header("authorization", auth)
      |> raw_post("/api/v2/webhooks/azure-devops", Jason.encode!(payload))

    assert conn.status == 202
    assert json_body(conn)["status"] == "ignored"
    assert Repo.aggregate(from(r in "pr_review_requests"), :count) == 0
  end

  defp github_headers(conn, ctx, delivery, signature) do
    conn
    |> put_req_header("x-github-event", "pull_request")
    |> put_req_header("x-github-hook-id", ctx.trigger.subscription_id)
    |> put_req_header("x-github-delivery", delivery)
    |> put_req_header("x-hub-signature-256", signature)
  end

  defp sign(secret, body), do: "sha256=" <> Base.encode16(:crypto.mac(:hmac, :sha256, secret, body), case: :lower)

  defp enable_reviewer do
    Application.put_env(:symmetry_control, :pr_review,
      enabled: true,
      endpoint: "http://127.0.0.1:9/review",
      api_key: "review-key",
      automation_actors: ["symmetry-bot"],
      providers: %{github: %{base_url: "http://127.0.0.1:9", token: "gh-tok"}}
    )
  end

  defp github_payload(overrides \\ %{}) do
    Map.merge(
      %{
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
      },
      overrides
    )
  end

  # Real Microsoft Azure DevOps Service Hook PR payload shape:
  # integer notificationId + PR fields directly under `resource` + `lastMergeTargetCommit` vs `lastMergeCommit`.
  defp azure_documented_payload(subscription_id, notification_id) do
    %{
      "subscriptionId" => subscription_id,
      "notificationId" => notification_id,
      "eventType" => "git.pullrequest.created",
      "resource" => %{
        "pullRequestId" => 7,
        "status" => "active",
        "isDraft" => false,
        "title" => "ADO change",
        "sourceRefName" => "refs/heads/feature",
        "targetRefName" => "refs/heads/main",
        "createdBy" => %{"uniqueName" => "dev@example.com"},
        "lastMergeSourceCommit" => %{"commitId" => @head_oid},
        "lastMergeTargetCommit" => %{"commitId" => @base_oid},
        "lastMergeCommit" => %{"commitId" => @synthetic_merge_oid},
        "repository" => %{
          "id" => "repo-ado-1",
          "remoteUrl" => "https://dev.azure.com/acme/project/_git/repo"
        }
      }
    }
  end

  defp delivery_count do
    Repo.aggregate(from(d in "webhook_deliveries"), :count)
  end

  defp job_count do
    Repo.aggregate(from(j in Oban.Job, where: j.queue == "pr_review"), :count)
  end
end
