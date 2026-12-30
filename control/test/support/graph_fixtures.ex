defmodule SymmetryControl.GraphFixtures do
  @moduledoc false

  import Ecto.Query

  alias SymmetryControl.Accounts
  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.Gdd.Intents
  alias SymmetryControl.Params
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Steering
  alias SymmetryControl.Worktrees.WriterLock

  def project do
    team = Accounts.ensure_team!()

    "projects"
    |> Repo.insert_all(
      [%{team_id: Ecto.UUID.dump!(team.id), name: "Project", slug: "project-#{Ecto.UUID.generate()}"}],
      returning: [:id]
    )
    |> elem(1)
    |> hd()
    |> Map.fetch!(:id)
    |> Ecto.UUID.load!()
  end

  def bundle_revision(attrs \\ %{}) do
    team = Accounts.ensure_team!()
    rev = Map.get(attrs, :revision, System.unique_integer([:positive]))
    default_sha = :sha256 |> :crypto.hash("bundle-#{rev}") |> Base.encode16(case: :lower)

    "harness_bundle_revisions"
    |> Repo.insert_all(
      [
        %{
          team_id: Ecto.UUID.dump!(team.id),
          revision: rev,
          bundle_oid: Map.get(attrs, :bundle_oid, String.duplicate("b", 40)),
          manifest: Map.get(attrs, :manifest, %{}),
          manifest_sha256: Map.get(attrs, :manifest_sha256, default_sha)
        }
      ],
      returning: [:id]
    )
    |> elem(1)
    |> hd()
    |> Map.fetch!(:id)
    |> Ecto.UUID.load!()
  end

  def task(project_id, user, attrs \\ %{}) do
    task_id = Ecto.UUID.generate()

    Repo.insert_all("tasks", [
      %{
        id: Ecto.UUID.dump!(task_id),
        project_id: Ecto.UUID.dump!(project_id),
        number: System.unique_integer([:positive]),
        title: Map.get(attrs, :title, "Workroom task"),
        state: "open",
        execution_mode: Map.get(attrs, :execution_mode, "interactive"),
        driver_user_id: Ecto.UUID.dump!(user.id),
        driver_revision: Map.get(attrs, :driver_revision, 1),
        mode_generation: Map.get(attrs, :mode_generation, 1),
        host_instance_id: UUID.dump(Map.get(attrs, :host_instance_id)),
        worktree_id: UUID.dump(Map.get(attrs, :worktree_id))
      }
    ])

    Repo.insert_all("task_contract_revisions", [
      %{
        task_id: Ecto.UUID.dump!(task_id),
        revision: 1,
        body: "Initial contract",
        authored_by_user_id: Ecto.UUID.dump!(user.id)
      }
    ])

    task_id
  end

  def workroom(project_id, attrs \\ %{}) do
    id = Ecto.UUID.generate()
    max_hops = Map.get(attrs, :max_agent_hops, 3)

    Repo.insert_all("workrooms", [
      %{
        id: Ecto.UUID.dump!(id),
        project_id: Ecto.UUID.dump!(project_id),
        task_id: UUID.dump(Map.get(attrs, :task_id)),
        max_agent_hops: max_hops,
        agent_hops_remaining: max_hops,
        default_agent_profile: Map.get(attrs, :default_agent_profile, "codex")
      }
    ])

    id
  end

  def worktree(instance, attrs \\ %{}) do
    id = Map.get(attrs, :id, Ecto.UUID.generate())
    default_local_id = :sha256 |> :crypto.hash(id) |> Base.encode16(case: :lower)
    local_worktree_id = Map.get(attrs, :local_worktree_id, default_local_id)

    Repo.insert_all("worktrees", [
      %{
        id: Ecto.UUID.dump!(id),
        instance_id: Ecto.UUID.dump!(instance.id),
        local_worktree_id: local_worktree_id,
        git_dir_fs_id: "git-dir:#{Ecto.UUID.generate()}",
        toplevel_fs_id: "toplevel:#{Ecto.UUID.generate()}",
        git_common_dir_fs_id: "common:#{Ecto.UUID.generate()}",
        display_path: Map.get(attrs, :display_path, "C:/repo")
      }
    ])

    id
  end

  def run(instance, owner_user, workroom_id, attrs \\ %{}) do
    run_id = Ecto.UUID.generate()
    claim_id = Ecto.UUID.generate()
    request_id = Ecto.UUID.generate()
    run_token = Token.random("sym_run_", 32)
    session_id = Map.get(attrs, :harness_session_id)
    cause_seq = Map.get(attrs, :cause_event_seq, System.unique_integer([:positive]))

    room_meta =
      Repo.one(
        from(w in "workrooms",
          where: w.id == type(^workroom_id, :binary_id),
          select: %{room_seq: w.room_seq, redaction_version: w.redaction_version}
        )
      ) || %{room_seq: 0, redaction_version: 0}

    Repo.insert_all("execution_requests", [
      %{
        id: Ecto.UUID.dump!(request_id),
        workroom_id: Ecto.UUID.dump!(workroom_id),
        task_id: UUID.dump(Map.get(attrs, :task_id)),
        kind: Map.get(attrs, :kind, "chat_turn"),
        disposition: Map.get(attrs, :disposition, "wake"),
        access_mode: Map.get(attrs, :access_mode, "writer"),
        target_agent_profile: Map.get(attrs, :target_agent_profile, "codex"),
        cause_event_seq: cause_seq,
        epoch_id: Map.get(attrs, :epoch_id, 0),
        state: "running"
      }
    ])

    Repo.insert_all("runs", [
      %{
        id: Ecto.UUID.dump!(run_id),
        execution_request_id: Ecto.UUID.dump!(request_id),
        instance_id: Ecto.UUID.dump!(instance.id),
        generation: 1,
        claim_id: Ecto.UUID.dump!(claim_id),
        access_mode: Map.get(attrs, :access_mode, "writer"),
        epoch_id: Map.get(attrs, :epoch_id, 0),
        seed_room_seq: Map.get(attrs, :seed_room_seq, room_meta.room_seq),
        seed_redaction_version: Map.get(attrs, :seed_redaction_version, room_meta.redaction_version),
        state: "running",
        started_room_seq: 0,
        observed_room_seq: 0,
        harness_session_id: session_id
      }
    ])

    Repo.insert_all("leases", [
      %{
        run_id: Ecto.UUID.dump!(run_id),
        claim_id: Ecto.UUID.dump!(claim_id),
        lease_token_sha256: Token.hash(run_token),
        runtime_epoch: Map.get(attrs, :runtime_epoch, 0),
        expires_at: Map.get(attrs, :expires_at, DateTime.shift(DateTime.utc_now(), minute: 10))
      }
    ])

    %{
      run_id: run_id,
      run_token: run_token,
      claim_id: claim_id,
      generation: 1,
      runtime_epoch: Map.get(attrs, :runtime_epoch, 0),
      request_id: request_id,
      harness_session_id: session_id,
      instance: instance,
      user: owner_user,
      workroom_id: workroom_id
    }
  end

  def start_turn(run, attrs \\ %{}) do
    run_row =
      Repo.one(
        from(r in "runs",
          where: r.id == type(^run.run_id, :binary_id),
          select: %{
            observed_room_seq: r.observed_room_seq,
            seed_room_seq: r.seed_room_seq,
            seed_redaction_version: r.seed_redaction_version,
            last_turn_id: r.last_turn_id
          }
        )
      )

    room_row =
      Repo.one(
        from(w in "workrooms",
          where: w.id == type(^run.workroom_id, :binary_id),
          select: %{room_seq: w.room_seq, redaction_version: w.redaction_version}
        )
      )

    default_seed =
      if is_nil(run_row) do
        (room_row && room_row.room_seq) || 0
      else
        max(run_row.observed_room_seq, run_row.seed_room_seq)
      end

    default_rv = (room_row && room_row.redaction_version) || (run_row && run_row.seed_redaction_version) || 0
    turn_id = Map.get(attrs, :turn_id, "turn_#{System.unique_integer([:positive])}")
    steer_mode = Map.get(attrs, :steer_mode, "native_mid_turn")
    seed_room_seq = Map.get(attrs, :seed_room_seq, default_seed)
    redaction_version = Map.get(attrs, :redaction_version, default_rv)

    base_attrs = %{
      turn_id: turn_id,
      steer_mode: steer_mode,
      seed_room_seq: seed_room_seq,
      redaction_version: redaction_version,
      claim_id: run.claim_id
    }

    {:ok, receipt} = Steering.start_turn(run.run_id, run_credential(run), base_attrs)

    receipt
  end

  def user_credential(user) do
    %Credential{kind: :user_session, id: Ecto.UUID.generate(), user_id: user.id, user: user}
  end

  def instance_credential(instance) do
    %Credential{
      kind: :instance_token,
      id: instance.id,
      instance_id: instance.id,
      user_id: instance.owner_user_id,
      user: nil
    }
  end

  def run_credential(run) do
    %Credential{
      kind: :run_token,
      id: run.run_id,
      instance_id: run.instance.id,
      user_id: run.user.id,
      raw_token: run.run_token
    }
  end

  def claim(instance, worktree_id, run) do
    fn ->
      claim = WriterLock.lock_or_create!(instance.id, worktree_id)

      cond do
        claim.owner_run_id == run.run_id ->
          %{acquired: true, replayed: true, run_id: run.run_id, claim_id: run.claim_id, lock_version: claim.lock_version}

        not is_nil(claim.owner_run_id) or not is_nil(claim.active_switch_id) or
            not is_nil(claim.fenced_until_stop_of_run_id) ->
          Repo.rollback(:worktree_claimed)

        true ->
          :ok = WriterLock.bind_owner!(claim, run.run_id, WriterLock.fence(run.claim_id))
          updated = WriterLock.fetch(instance.id, worktree_id)

          %{
            acquired: true,
            replayed: false,
            run_id: run.run_id,
            claim_id: run.claim_id,
            lock_version: updated.lock_version
          }
      end
    end
    |> Repo.transaction()
    |> case do
      {:ok, receipt} -> receipt
      {:error, reason} -> raise "GraphFixtures.claim failed: #{inspect(reason)}"
    end
  end

  def stop_proof(run, mechanism \\ "linux_process_group") do
    %{
      "run_id" => Params.get(run, :run_id),
      "claim_id" => Params.get(run, :claim_id),
      "os_mechanism" => mechanism,
      "wait_stopped" => true
    }
  end

  def release_attrs(run, local_worktree_id) do
    %{
      "schema_version" => "symmetry.v2.worktree_release",
      "local_worktree_id" => local_worktree_id,
      "stop_proof" => stop_proof(run)
    }
  end

  def record_intent_receipt(intent_id, instance_id, state, receipt) do
    intent =
      Repo.one!(
        from(g in "gdd_stage_intents",
          where: g.id == type(^intent_id, :binary_id),
          select: %{
            action_key: g.action_key,
            task_id: g.task_id,
            stage: g.stage,
            subject_commit_oid: g.subject_commit_oid
          }
        )
      )

    body = %{
      "schema_version" => "symmetry.v2.gdd_stage_receipt",
      "action_key" => intent.action_key,
      "task_id" => Ecto.UUID.load!(intent.task_id),
      "stage" => intent.stage,
      "subject_commit_oid" => intent.subject_commit_oid,
      "state" => state,
      "remote_receipt" => receipt
    }

    case Intents.record_receipt(intent.action_key, body, %Credential{kind: :instance_token, instance_id: instance_id}) do
      {:ok, {tag, _payload}} ->
        {:ok, fetch_intent!(intent_id), tag}

      {:error, reason} ->
        {:error, reason}
    end
  end

  defp fetch_intent!(intent_id) do
    task_id =
      Repo.one!(
        from(g in "gdd_stage_intents",
          where: g.id == type(^intent_id, :binary_id),
          select: g.task_id
        )
      )

    task_id
    |> Ecto.UUID.load!()
    |> Intents.for_task()
    |> Enum.find(&(&1.id == intent_id))
  end
end
