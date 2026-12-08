# Phase execution and durable fixture provisioning for credentialed-provider-witness.exs.
# Loaded via Code.require_file/1; never executed directly.

defmodule CredentialedProviderWitness.Phases do
  alias CredentialedProviderWitness.HTTP
  alias CredentialedProviderWitness.Policy
  alias SymmetryControl.{Goals, Integrations, Orchestration, Repo, Workspaces}
  alias SymmetryControl.Goals.{ContextSnapshot, Goal, GoalRevision}
  alias SymmetryControl.Integrations.{ProviderAccess, ProviderActionIntent}
  alias SymmetryControl.Orchestration.Run
  alias SymmetryControl.Orchestration.Task, as: ControlTask
  alias SymmetryControl.Workspaces.{ProjectResource, WorkItem}

  def setup!(config) do
    Policy.ensure!(not File.exists?(Policy.path("state.json")), "existing_state_refused")

    Policy.ensure!(
      is_nil(Repo.get(ProjectResource, config["resource_id"])),
      "existing_resource_refused"
    )

    {:ok, project} =
      Workspaces.create_project(%{
        name: config["namespace"],
        key: "W" <> String.slice(String.replace(Ecto.UUID.generate(), "-", ""), 0, 7),
        default_agent_profile: "codex",
        default_workspace: "primary"
      })

    # A retry after a partial run finds the same submission already applied and
    # answers with the replayed row; both shapes carry the connection.
    connection =
      case Integrations.create_connection(%{
             provider: "github",
             name: config["namespace"],
             account_ref: "wxxb789",
             capabilities: ["repositories", "changes"]
           }) do
        {:ok, connection} -> connection
        {:replayed, connection} -> connection
      end

    resource =
      %ProjectResource{id: config["resource_id"]}
      |> ProjectResource.changeset(%{
        project_id: project.id,
        connection_id: connection.id,
        provider: "github",
        kind: "repository",
        name: config["namespace"],
        external_ref: Policy.fixture()
      })
      |> Repo.insert!()

    Policy.set_context(%{
      resource_id: resource.id,
      connection_id: connection.id,
      project_id: project.id
    })

    {:ok, headers} = SymmetryControl.Integrations.Auth.github_headers(connection)
    {:ok, identity} = SymmetryControl.Integrations.Providers.GitHub.check(connection, headers)
    Policy.ensure!(identity["actor"] == "wxxb789", "provider_identity_mismatch")
    {:ok, resource} = Integrations.sync_resource(resource.id)

    Policy.ensure!(
      resource.metadata["repository_id"] == Policy.repository_id() and
        resource.metadata["repository_node_id"] == Policy.node_id(),
      "provider_repository_identity_mismatch"
    )

    preflight_subject!(headers, config["source_branch"], config["success_subject"])
    preflight_subject!(headers, config["failure_branch"], config["failure_subject"])
    preflight_subject!(headers, "main", config["failure_subject"])

    success =
      scoped_claim!(
        project,
        resource,
        config["success_subject"],
        config["source_branch"],
        "success"
      )

    failure =
      scoped_claim!(
        project,
        resource,
        config["failure_subject"],
        config["failure_branch"],
        "failure"
      )

    state = %{
      project_id: project.id,
      connection_id: connection.id,
      resource_id: resource.id,
      success: success,
      failure: failure,
      actions: Map.new(["success", "failure", "timeout", "crash"], &{&1, Ecto.UUID.generate()})
    }

    Policy.write!("state.json", state)
    Policy.authorize_state!(config, Policy.read!(Policy.path("state.json")))
    success = state_context("success")
    input = input("success")
    result = execute!(success, "success", "change.upsert", input)
    Policy.ensure!(match?({:ok, _}, result), "upsert_not_succeeded")
    Policy.ensure!(intent("success").state == "succeeded", "upsert_not_durable")
    mutations = Policy.mutation_count()
    Policy.ensure!(mutations == 1, "upsert_requires_one_real_mutation")
    requests = length(Policy.audits())

    Policy.ensure!(
      execute!(success, "success", "change.upsert", input) == result,
      "success_replay_mismatch"
    )

    Policy.ensure!(
      execute!(success, "success", "change.upsert", Map.put(input, "title", "conflict")) ==
        {:error, :idempotency_conflict},
      "changed_payload_not_conflicting"
    )

    Policy.ensure!(
      Policy.mutation_count() == mutations and length(Policy.audits()) == requests,
      "success_replay_redispatched"
    )

    failure = state_context("failure")
    failed = execute!(failure, "failure", "change.upsert", input("failure"))

    Policy.ensure!(
      match?({:error, _}, failed) and intent("failure").state == "failed",
      "failure_not_definitive"
    )

    failure_requests =
      Policy.audits()
      |> Enum.filter(&(&1["action_id"] == action("failure") and &1["method"] == "POST"))

    Policy.ensure!(
      length(failure_requests) == 1 and hd(failure_requests)["provider_status"] == 422,
      "real_provider_422_required"
    )

    mutations = Policy.mutation_count()
    requests = length(Policy.audits())

    Policy.ensure!(
      execute!(failure, "failure", "change.upsert", input("failure")) == failed,
      "failure_replay_mismatch"
    )

    Policy.ensure!(
      Policy.mutation_count() == mutations and length(Policy.audits()) == requests,
      "failure_replay_redispatched"
    )

    Policy.write!("setup-observations.json", %{
      binding: Policy.receipt_binding(),
      identity: identity,
      success: result_value(result),
      failure: result_value(failed),
      success_action_id: action("success"),
      failure_action_id: action("failure"),
      mutation_count: mutations
    })
  end

  def held_update!(label) do
    context = state_context("success")

    Policy.ensure!(
      is_nil(
        Repo.get_by(ProviderActionIntent, run_id: context["run_id"], action_id: action(label))
      ),
      "existing_mutation_refused"
    )

    before = Policy.mutation_count()

    Policy.set_context(
      Map.merge(context, %{"action_id" => action(label), "operation" => "change.update"})
    )

    Agent.update(CredentialedProviderWitness.State, &%{&1 | hold: label})
    requester = Task.async(fn -> execute!(context, label, "change.update", input(label)) end)

    worker =
      receive do
        {:provider_acknowledged, worker, ^label} -> worker
      after
        25_000 -> Policy.fail!("provider_ack_barrier_timeout")
      end

    reference = Process.monitor(worker)
    Policy.ensure!(intent(label).state == "executing", "ack_not_before_finalization")
    Policy.ensure!(Policy.mutation_count() == before + 1, "held_action_mutation_count")

    Policy.write!("barrier-#{label}.json", %{
      binding: Policy.receipt_binding(),
      action_id: action(label),
      operation: "change.update",
      state: "executing",
      provider_acknowledged: true,
      response_delivered_to_broker: false,
      beam_pid: System.pid(),
      worker: inspect(worker),
      evidence_class:
        if(label == "crash",
          do: "whole BEAM halt after real provider acknowledgement",
          else: "broker dispatch deadline after withheld real provider response"
        )
    })

    Policy.snapshot!("#{label}-executing")
    if label == "crash", do: System.halt(86)

    reader_options =
      Keyword.take(Repo.config(), [
        :hostname,
        :port,
        :username,
        :password,
        :database,
        :ssl,
        :ssl_opts
      ])

    # This independent Postgrex connection cannot borrow the Repo/Sandbox session.
    # Its idle fixture transaction starts only after the real PATCH was ACKed.
    {:ok, reader} = Postgrex.start_link(reader_options)

    try do
      DBConnection.run(
        reader,
        fn connection ->
          try do
            Postgrex.query!(connection, "BEGIN", [])
            project_id = Ecto.UUID.dump!(context["project_id"])

            locked =
              Postgrex.query!(
                connection,
                "SELECT id FROM projects WHERE id = $1::uuid FOR SHARE",
                [project_id]
              )

            Policy.ensure!(
              locked.rows == [[project_id]],
              "independent_project_share_not_acquired"
            )

            Policy.ensure!(
              Process.alive?(worker) and intent(label).state == "executing",
              "independent_reader_not_before_timeout"
            )

            %{rows: [[backend_pid]]} = Postgrex.query!(connection, "SELECT pg_backend_pid()", [])

            # No synthetic timeout message: the production broker's configured timer kills
            # the held dispatch worker. Its ordinary recovery sweeps mark/read back it.
            receive do
              {:DOWN, ^reference, :process, ^worker, :killed} -> :ok
            after
              35_000 -> Policy.fail!("production_dispatch_timer_not_observed")
            end

            Policy.ensure!(
              Task.await(requester, 5_000) == {:error, :provider_failure},
              "timeout_request_outcome_mismatch"
            )

            await_state!(label, "unknown", 5_000)
            Policy.snapshot!("timeout-unknown")
            await_state!(label, "succeeded", 30_000)
            completed = intent(label)

            Policy.ensure!(
              completed.state == "succeeded" and
                completed.result["readback_status"] == "confirmed",
              "timeout_exact_readback_missing"
            )

            Policy.ensure!(
              completed.result["projected"] == true,
              "reader_guarded_projection_missing"
            )

            count = Policy.mutation_count()
            requests = length(Policy.audits())
            stored_result = intent(label).result

            Policy.ensure!(
              execute!(context, label, "change.update", input(label)) == {:ok, stored_result},
              "timeout_replay_failed"
            )

            Policy.ensure!(
              Policy.mutation_count() == count and count == before + 1 and
                length(Policy.audits()) == requests,
              "timeout_readback_redispatched"
            )

            Policy.write!("timeout-observations.json", %{
              binding: Policy.receipt_binding(),
              action_id: action(label),
              executing_then_unknown_then_succeeded: true,
              independent_project_share_held: true,
              projection_completed_before_reader_release: true,
              project_id: context["project_id"],
              independent_reader_backend_pid: backend_pid,
              status_while_reader_held: %{
                state: completed.state,
                readback_status: completed.result["readback_status"],
                projected: completed.result["projected"]
              },
              project_lock_compatibility:
                "Independent FOR SHARE reader remains held through confirmed projection; the old exclusive FOR UPDATE upgrade would wait for this reader to release",
              broker_timeout_ms: 30_000,
              upstream_timeout_observed: false,
              fault: "real provider acknowledged; response withheld locally",
              mutation_delta: 1
            })
          after
            Postgrex.query(connection, "ROLLBACK", [])
          end
        end,
        timeout: 90_000
      )
    after
      if Process.alive?(reader), do: GenServer.stop(reader)
    end
  end

  def recovery_before_start! do
    Policy.set_context(state_context("success"))

    Policy.ensure!(
      Policy.read!(Policy.path("barrier-crash.json"))["beam_pid"] != System.pid(),
      "fresh_beam_required"
    )

    Policy.ensure!(
      intent("crash").state in ["executing", "unknown", "succeeded"],
      "crash_recovery_state_invalid"
    )

    Policy.snapshot!("restart-before-broker")

    Policy.write!("restart-before-broker.json", %{
      binding: Policy.receipt_binding(),
      beam_pid: System.pid(),
      crash_action_id: action("crash"),
      state: intent("crash").state,
      mutation_count: Policy.mutation_count()
    })
  end

  def verify_read_only_probe!(phase) do
    expected_method = if phase == "recover", do: :post, else: :patch
    controller = self()
    observer_id = make_ref()

    observer = fn registered, event, _name ->
      case event do
        {:noreply, %{jobs: jobs}} ->
          Enum.reduce(jobs, registered, fn {worker, job}, seen ->
            if MapSet.member?(seen, worker) do
              seen
            else
              send(controller, {:read_only_probe_job_registered, worker, job.intent_id})
              MapSet.put(seen, worker)
            end
          end)

        {:in, {:provider_action_complete, pid, _result}} ->
          send(controller, {:read_only_probe_job_complete, pid})
          registered

        _ ->
          registered
      end
    end

    :ok = :sys.install(ProviderAccess, {observer_id, observer, MapSet.new()})
    probe = seed_read_only_probe!(phase)
    probe_id = probe.id
    send(ProviderAccess, :recover_interrupted_dispatches)

    worker =
      receive do
        {:read_only_probe_job_registered, worker, ^probe_id} -> worker
      after
        25_000 -> Policy.fail!("read_only_recovery_probe_not_dispatched")
      end

    receive do
      {:read_only_provider_write_blocked, ^worker, ^expected_method} -> :ok
    after
      25_000 -> Policy.fail!("read_only_recovery_probe_not_blocked")
    end

    receive do
      {:read_only_probe_job_complete, ^worker} -> :ok
    after
      5_000 -> Policy.fail!("read_only_recovery_probe_not_finished")
    end

    :ok = :sys.remove(ProviderAccess, observer_id)
    stored = Repo.get!(ProviderActionIntent, probe.id)
    Policy.ensure!(stored.state == "unknown", "read_only_recovery_probe_not_attempted")

    # Finish this probe's readback before another phase/context can own the audit.
    send(ProviderAccess, :recover_interrupted_dispatches)

    ProviderAccess
    |> :sys.get_state()
    |> Map.fetch!(:jobs)
    |> Map.keys()
    |> Enum.each(fn pid ->
      reference = Process.monitor(pid)

      receive do
        {:DOWN, ^reference, :process, ^pid, _reason} -> :ok
      after
        25_000 -> Policy.fail!("read_only_probe_readback_not_finished")
      end
    end)

    Policy.ensure!(
      is_binary(Repo.get!(ProviderActionIntent, probe.id).failure["readback_observed_at"]),
      "read_only_probe_readback_missing"
    )

    requests = Enum.filter(Policy.audits(), &(&1["phase"] == phase))
    Policy.ensure!(Enum.all?(requests, &(&1["method"] == "GET")), "read_only_transport_mutation")

    Policy.write!("read-only-#{phase}.json", %{
      binding: Policy.receipt_binding(),
      action_id: probe.action_id,
      action_binding: probe.action_binding,
      operation: probe.operation,
      initial_state: "accepted",
      state: stored.state,
      blocked_method: expected_method |> Atom.to_string() |> String.upcase(),
      blocked_before_real_transport: true,
      provider_mutations: 0
    })
  end

  def recover! do
    context = state_context("success")

    Policy.set_context(
      Map.merge(context, %{"action_id" => action("crash"), "operation" => "change.update"})
    )

    count = Policy.mutation_count()
    await_state!("crash", "succeeded", 30_000)

    Policy.ensure!(
      intent("crash").result["readback_status"] == "confirmed",
      "restart_exact_readback_missing"
    )

    Policy.ensure!(Policy.mutation_count() == count, "restart_recovery_redispatched")
    requests = length(Policy.audits())
    stored_result = intent("crash").result
    result = execute!(context, "crash", "change.update", input("crash"))

    Policy.ensure!(
      result == {:ok, stored_result} and Policy.mutation_count() == count and
        length(Policy.audits()) == requests,
      "restart_replay_redispatched"
    )

    readbacks =
      Policy.audits()
      |> Enum.filter(
        &(&1["phase"] == "recover" and &1["method"] == "GET" and
            &1["intent_states"][action("crash")] == "unknown")
      )

    Policy.ensure!(readbacks != [], "unknown_before_exact_readback_not_observed")

    Policy.write!("restart-observations.json", %{
      binding: Policy.receipt_binding(),
      action_id: action("crash"),
      state: "succeeded",
      readback_status: "confirmed",
      result: result_value(result),
      mutation_count: count,
      restarted_beam_pid: System.pid()
    })
  end

  def finish! do
    state = Policy.read!(Policy.path("state.json"))
    Policy.set_context(state_context("success"))
    Policy.snapshot!("final")
    requests = Policy.audits()
    Policy.ensure!(Enum.count(requests, &(&1["method"] == "POST")) == 2, "unexpected_post_total")

    Policy.ensure!(
      Enum.count(requests, &(&1["method"] == "PATCH")) == 2,
      "unexpected_patch_total"
    )

    Policy.ensure!(
      Enum.all?(
        Enum.filter(requests, &(&1["provider_status"] in 200..299)),
        &is_binary(&1["rate_limit"]["used"])
      ),
      "provider_rate_limit_usage_missing"
    )

    Policy.write!("receipt.json", %{
      status: "passed_with_limitations",
      surface:
        "Control broker; separate standalone Linux BEAM processes; actual PostgreSQL; direct GitHub HTTPS",
      fixture: Policy.fixture(),
      repository_id: Policy.repository_id(),
      repository_node_id: Policy.node_id(),
      binding: Policy.receipt_binding(),
      actions: state["actions"],
      action_receipts:
        Enum.map(["success", "failure", "timeout", "crash"], fn label ->
          stored = intent(label)

          subject =
            state_context(if(label == "failure", do: "failure", else: "success"))["subject"]

          %{
            action_id: action(label),
            operation: stored.operation,
            resource_id: stored.resource_id,
            repository_id: Policy.repository_id(),
            repository_node_id: Policy.node_id(),
            subject: subject,
            subject_hash: Policy.subject_hash(subject),
            state: stored.state,
            action_binding: stored.action_binding,
            result: stored.result,
            failure: stored.failure
          }
        end),
      evidence_classes: [
        "real success",
        "exact replay with no mutation",
        "changed action payload conflict",
        "real provider HTTP 422 definitive failure",
        "production broker timeout with exact readback after locally withheld real response",
        "whole BEAM restart recovery with exact readback",
        "live credential locality and redaction",
        "provider-owned rate limit usage"
      ],
      mutations: %{post: 2, patch: 2},
      money: %{
        cost_microusd: nil,
        basis: "unknown",
        evidence_status: "unavailable",
        provider_http_status: nil,
        zero_or_not_billed_established: false,
        blocker:
          "No documented repository-scoped GitHub monetary usage endpoint exists for these PR API calls; account/org billing is outside authorized scope. No fabricated endpoint or unavailable response was requested."
      },
      redaction: %{
        credential_locality:
          "real production gh_cli Auth; operator Windows gh keyring via PATH wrapper; no fake credentials",
        patterns:
          "OAuth token and Authorization patterns checked in emitted output, every evidence file and allowlisted connection/intent/run durable snapshots",
        exact_value_comparison:
          "not performed: credentials are never retrieved for redaction inspection",
        excluded_fields: ["raw auth headers", "machine token", "broker token", "run lease token"],
        deterministic_fake_key_tests:
          "not run by this live witness; not represented as credentialed evidence"
      },
      limits: [
        "Control broker only: no daemon/native harness execution",
        "timeout fault is local response loss after real provider acknowledgement, not actual GitHub network timeout",
        "provider commit/ref identity verified here; tree_digest preparation evidence is separately parent-owned, optionally linked through subject_preparation_evidence, and not independently replayed by this runner",
        "no remote cleanup or automatic mutation retry",
        "monetary evidence unavailable and money unknown; rate limit counters are not money; goal completion is not asserted"
      ]
    })
  end

  defp preflight_subject!(headers, branch, subject) do
    ref = URI.encode(branch, &URI.char_unreserved?/1)

    {:ok, 200, _, body} =
      HTTP.request(
        :get,
        "https://api.github.com/repos/#{Policy.fixture()}/git/ref/heads/#{ref}",
        headers
      )

    Policy.ensure!(
      get_in(body, ["object", "sha"]) == subject["commit"],
      "provider_subject_commit_mismatch"
    )

    {:ok, 200, _, commit} =
      HTTP.request(
        :get,
        "https://api.github.com/repos/#{Policy.fixture()}/git/commits/#{subject["commit"]}",
        headers
      )

    # The operator's complete Subject is authoritative for tree_digest; record the
    # actual Git tree OID as a separate observation, never relabel it SHA-256.
    Policy.ensure!(is_binary(get_in(commit, ["tree", "sha"])), "provider_tree_identity_missing")

    Policy.write!("subject-#{branch |> String.replace("/", "_")}.json", %{
      subject: subject,
      subject_hash: Policy.subject_hash(subject),
      provider_commit_sha: commit["sha"],
      provider_git_tree_oid: get_in(commit, ["tree", "sha"]),
      tree_digest_source:
        "complete Subject supplied by parent fixture preparation; this runner does not independently recompute tree_digest",
      subject_preparation_evidence:
        Policy.transport_context().config["subject_preparation_evidence"]
    })
  end

  defp scoped_claim!(project, resource, subject, branch, label) do
    actions = ["change.upsert", "change.update"]
    target = %{"kind" => "branches", "source_branch" => branch, "target_branch" => "main"}

    {:ok, goal} =
      Repo.transaction(fn ->
        goal =
          %Goal{}
          |> Goal.changeset(%{
            project_id: project.id,
            title: "Credentialed provider #{label}",
            state: "active",
            current_revision: 1,
            event_sequence: 0
          })
          |> Repo.insert!()

        %GoalRevision{}
        |> GoalRevision.changeset(%{
          goal_id: goal.id,
          revision: 1,
          objective: "Witness approved fixture provider effect",
          non_goals: [],
          acceptance_contract: %{"checks" => ["credentialed-provider-witness"]},
          authority_policy: %{
            "operator_required_for_scope_change" => true,
            "operator_required_for_completion" => true,
            "publication_allowed" => false,
            "allowed_actions" => actions
          },
          execution_policy: policy(resource.id, actions),
          context_manifest: %{},
          reason: "operator-approved isolated acceptance fixture",
          actor_ref: "operator:wxxb789"
        })
        |> Repo.insert!()

        goal
      end)

    {:ok, item} =
      Workspaces.create_work_item(project.id, %{
        title: "Credentialed provider #{label}",
        status: "ready",
        priority: "high",
        assignee_type: "agent",
        agent_profile: "codex",
        workspace: "primary",
        repository_resource_id: resource.id,
        branch: branch
      })

    item =
      item
      |> WorkItem.goal_membership_changeset(%{
        goal_id: goal.id,
        admitted_revision: 1,
        acceptance_contract: %{"checks" => ["credentialed-provider-witness"]},
        integration: true,
        baseline_subject: subject,
        change_target: target
      })
      |> Repo.update!()

    snapshot =
      %ContextSnapshot{}
      |> ContextSnapshot.changeset(%{
        goal_id: goal.id,
        goal_revision: 1,
        work_item_id: item.id,
        schema_version: 1,
        content_hash: :crypto.hash(:sha256, Jason.encode!(subject)),
        payload: %{"subject" => subject}
      })
      |> Repo.insert!()

    {:ok, %{machine: machine}, :created} =
      Orchestration.enroll_machine(
        %{name: "Control broker fixture; no daemon", machine_token: Ecto.UUID.generate()},
        Ecto.UUID.generate(),
        enrollment_token: "local-witness",
        expected_enrollment_token: "local-witness"
      )

    {:ok, [runtime]} =
      Orchestration.register_runtimes(machine.id, Ecto.UUID.generate(), [
        %{
          runtime_key: label,
          name: "Control broker fixture; no native harness",
          capacity: 1,
          agent_profile: "codex",
          workspace: "primary",
          repository_resource_id: resource.id,
          capabilities: capabilities(),
          harness_kind: "codex",
          harness_version: "0.153.4",
          adapter_version: "symmetry-codex-1",
          adapter_protocol_version: 1
        }
      ])

    task =
      %ControlTask{}
      |> ControlTask.changeset(%{
        idempotency_key: Ecto.UUID.generate(),
        request_hash: :crypto.hash(:sha256, Ecto.UUID.generate()),
        request_hash_version: 1,
        work_item_id: item.id,
        goal_id: goal.id,
        goal_revision: 1,
        context_snapshot_id: snapshot.id,
        goal: "Witness scoped real provider operation",
        agent_profile: "codex",
        workspace: "primary",
        input: %{
          "subject" => subject,
          "provider_resource_ids" => [resource.id],
          "provider_scope" => %{
            "resource_ids" => [resource.id],
            "operations_by_resource" => %{resource.id => actions},
            "change_target" => target
          }
        },
        required_capabilities: %{"provider_access" => true},
        state: "assigned",
        current_generation: 1,
        attempt_generation: 1,
        purpose: "implement",
        admission_key: Ecto.UUID.generate(),
        allowed_runtime_ids: [],
        max_run_attempts: 1
      })
      |> Repo.insert!()

    now = DateTime.utc_now()

    run =
      %Run{}
      |> Run.changeset(%{
        task_id: task.id,
        runtime_id: runtime.id,
        generation: 1,
        state: "assigned",
        assigned_at: now,
        assignment_expires_at: DateTime.add(now, 60, :second)
      })
      |> Repo.insert!()

    {:ok, run} =
      Goals.claim(
        run.id,
        %{
          "runtime_id" => runtime.id,
          "runtime_epoch" => 1,
          "generation" => 1,
          "claim_id" => Ecto.UUID.generate()
        },
        lease_duration_ms: 900_000
      )

    # Claim through normal provider-scope lock/issue/persist, as the controller does.
    if is_nil(run.provider_access_snapshot) do
      {:ok, run} =
        Repo.transaction(fn ->
          {:ok, scope} = ProviderAccess.lock_claim_scope(run.id)
          {:ok, access} = ProviderAccess.issue(scope, run, task)
          {:ok, stored} = ProviderAccess.persist_claim_access(run, access)
          stored
        end)

      Policy.ensure!(not is_nil(run.provider_access_snapshot), "claim_access_not_persisted")
    end

    %{
      project_id: project.id,
      goal_id: goal.id,
      task_id: task.id,
      run_id: run.id,
      work_item_id: item.id,
      runtime_id: runtime.id,
      subject: subject,
      subject_hash: Policy.subject_hash(subject)
    }
  end

  defp seed_read_only_probe!(phase) do
    # Separate still-authorized work must not escape through the broker's global sweep.
    source = intent(if(phase == "recover", do: "failure", else: "success"))
    state = Policy.read!(Policy.path("state.json"))
    resource = Repo.get!(ProjectResource, source.resource_id)
    project = Repo.get!(SymmetryControl.Workspaces.Project, state["project_id"])

    # A preserved crashed run may have expired; do not renew or alter its fence.
    claim =
      scoped_claim!(
        project,
        resource,
        source.action_binding["subject"],
        source.action_binding["target"]["source_branch"],
        "read-only-#{phase}"
      )

    run = Repo.get!(Run, claim.run_id)
    item = Repo.get!(WorkItem, claim.work_item_id)
    connection = Repo.get!(SymmetryControl.Integrations.Connection, source.connection_id)
    action_id = Ecto.UUID.generate()

    attrs =
      source
      |> Map.from_struct()
      |> Map.merge(%{
        run_id: run.id,
        task_id: claim.task_id,
        runtime_id: claim.runtime_id,
        work_item_id: item.id,
        runtime_epoch: run.claimed_runtime_epoch,
        generation: run.generation,
        claim_id: run.claim_id,
        resource_lock_version: resource.lock_version,
        connection_lock_version: connection.lock_version,
        work_item_lock_version: item.lock_version,
        action_id: action_id,
        action_binding:
          Map.merge(source.action_binding, %{
            "action_id" => action_id,
            "run_id" => run.id,
            "task_id" => claim.task_id
          }),
        state: "accepted"
      })

    authorization =
      Policy.transport_context().authorizations[source.action_id]
      |> Map.merge(Map.new(claim, fn {key, value} -> {Atom.to_string(key), value} end))
      |> Map.put("action_id", action_id)

    Agent.update(CredentialedProviderWitness.State, fn state ->
      %{state | authorizations: Map.put(state.authorizations, action_id, authorization)}
    end)

    Policy.set_context(
      claim
      |> Map.new(fn {key, value} -> {Atom.to_string(key), value} end)
      |> Map.merge(%{"action_id" => action_id, "operation" => source.operation})
    )

    %ProviderActionIntent{}
    |> ProviderActionIntent.accept_changeset(attrs)
    |> Repo.insert!()
  end

  defp execute!(context, label, operation, input) do
    context = Map.merge(context, %{"action_id" => action(label), "operation" => operation})
    Policy.set_context(context)
    run = Repo.get!(Run, context["run_id"])
    task = Repo.get!(ControlTask, context["task_id"])
    {:ok, access} = ProviderAccess.replay_claim_access(run, task)

    ProviderAccess.execute(
      access.token,
      action(label),
      Policy.transport_context().config["resource_id"],
      operation,
      input
    )
  end

  defp input(label) do
    %{
      "title" => "#{Policy.transport_context().config["namespace"]} #{label}",
      "body" => "Approved isolated Control broker acceptance witness: #{label}."
    }
  end

  defp state_context(label), do: Policy.read!(Policy.path("state.json"))[label]
  defp action(label), do: Policy.read!(Policy.path("state.json"))["actions"][label]

  defp intent(label) do
    Repo.get_by!(ProviderActionIntent,
      resource_id: Policy.transport_context().config["resource_id"],
      action_id: action(label)
    )
  end

  defp result_value({:ok, value}), do: %{outcome: "ok", result: value}

  defp result_value({:error, reason}) when is_atom(reason),
    do: %{outcome: "error", reason: Atom.to_string(reason)}

  defp result_value(_), do: %{outcome: "error", reason: "unclassified"}

  defp await_state!(label, expected, timeout),
    do: await_state_until!(label, expected, System.monotonic_time(:millisecond) + timeout)

  defp await_state_until!(label, expected, deadline) do
    if intent(label).state != expected do
      Policy.ensure!(
        System.monotonic_time(:millisecond) < deadline,
        "expected_intent_state_not_observed"
      )

      Process.sleep(10)
      await_state_until!(label, expected, deadline)
    end
  end

  defp capabilities,
    do: %{
      "provider_access" => true,
      "structured_input" => true,
      "interactive" => true,
      "adapter" => %{
        "kind" => "codex",
        "native_version" => "0.153.4",
        "implementation_version" => "symmetry-codex-1",
        "protocol_version" => 1,
        "operations" => %{
          "start" => true,
          "events" => true,
          "cancel" => true,
          "resume" => false,
          "handoff" => false,
          "guidance" => "next_turn",
          "pause" => "unsupported",
          "approval_response" => false,
          "usage" => "reported",
          "hard_cost_limit" => false
        }
      }
    }

  defp policy(id, actions),
    do: %{
      "automatic_execution" => false,
      "max_parallel_tasks" => 1,
      "max_task_admissions" => 1,
      "max_run_attempts_per_task" => 1,
      "budget_limit_microusd" => nil,
      "per_run_cost_limit_microusd" => nil,
      "budget_mode" => "soft",
      "hard_cost_limit_required" => false,
      "allowed_runtime_ids" => [],
      "allowed_model_profiles" => [],
      "final_acceptance" => "operator",
      "allowed_actions" => actions,
      "allowed_resource_ids" => [id]
    }
end
