defmodule SymmetryControl.Worktrees do
  @moduledoc """
  Physical worktree registration, heartbeat bookkeeping, and the single-writer
  claim keyed by `(instance_id, worktree_id)`.

  Registration collapses every caller path alias onto one Control row because the
  daemon submits host filesystem identity, not a path. The writer claim is never
  released by turn completion or a lease: only the same owning run may release it
  and only with a durable `WaitStopped` proof.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.Query

  @active_run_states ["claimed", "running", "stopping"]

  @type register_error ::
          :unauthorized
          | :instance_mismatch
          | :worktree_identity_conflict
          | :worktree_not_found

  @ack_schema "symmetry.v2.worktree_ack"

  @spec register(map(), Credential.t()) ::
          {:ok, {:created | :updated, map()}} | {:error, register_error()}
  def register(attrs, %Credential{kind: :instance_token, instance_id: instance_id}) do
    with :ok <- same_instance(attrs["instance_id"], instance_id) do
      Repo.transaction(fn ->
        instance = instance_row!(instance_id)

        # Every identity constraint Control enforces is resolved here, so a
        # colliding physical id never reaches an unhandled unique violation.
        # Use Repo.all so a request whose git_dir_fs_id matches row A and whose
        # toplevel_fs_id/local_worktree_id matches row B returns 409 cleanly
        # instead of raising Ecto.MultipleResultsError.
        matches =
          Repo.all(
            from w in "worktrees",
              where:
                w.instance_id == ^instance.id and
                  (w.git_dir_fs_id == ^attrs["git_dir_fs_id"] or
                     w.toplevel_fs_id == ^attrs["toplevel_fs_id"] or
                     w.local_worktree_id == ^attrs["worktree_id"]),
              order_by: [asc: w.id],
              select: %{
                id: w.id,
                local_worktree_id: w.local_worktree_id,
                git_dir_fs_id: w.git_dir_fs_id,
                toplevel_fs_id: w.toplevel_fs_id,
                read_only: w.read_only
              },
              lock: "FOR UPDATE"
          )

        case matches do
          [] ->
            worktree_id = insert_worktree!(instance, attrs)
            {:created, registration_ack(instance_id, worktree_id, instance, attrs, "created")}

          [existing] ->
            if identity_matches?(existing, attrs) do
              worktree_id = update_worktree!(existing.id, existing.read_only, attrs)
              {:updated, registration_ack(instance_id, worktree_id, instance, attrs, "updated")}
            else
              Repo.rollback(:worktree_identity_conflict)
            end

          [_first, _second | _rest] ->
            Repo.rollback(:worktree_identity_conflict)
        end
      end)
    end
  end

  def register(_attrs, _credential), do: {:error, :unauthorized}

  @spec heartbeat(map(), Credential.t()) :: {:ok, map()} | {:error, term()}
  def heartbeat(attrs, %Credential{kind: :instance_token, instance_id: instance_id}) do
    with :ok <- same_instance(attrs["instance_id"], instance_id) do
      Repo.transaction(fn ->
        instance = instance_row!(instance_id)
        now = now()
        worktrees = attrs["worktrees"] || []

        Enum.each(worktrees, fn entry ->
          local = entry["local_worktree_id"]
          incoming = entry["read_only"] || %{}

          existing =
            Repo.one(
              from(w in "worktrees",
                where: w.instance_id == ^instance.id and w.local_worktree_id == ^local,
                select: %{id: w.id, read_only: w.read_only},
                lock: "FOR UPDATE"
              )
            )

          if is_nil(existing), do: Repo.rollback(:worktree_not_registered)

          # P2-09: Merge/preserve projected `diff_stat` and `patch_preview` fields on normal
          # heartbeats instead of clobbering the entire `read_only` map when heartbeat only
          # reports summary fields!
          merged_read_only = preserve_projected_diff_fields(existing.read_only, incoming)

          Repo.update_all(
            from(w in "worktrees", where: w.id == ^existing.id),
            set: [read_only: merged_read_only, reported_at: now, updated_at: now]
          )
        end)

        harness = attrs["harness"] || %{}
        provenance = harness["provenance"] || %{}

        case validate_bundle_reference(instance.team_id, harness["bundle_revision_id"]) do
          :ok ->
            Repo.insert_all(
              "instance_harness_status",
              [
                %{
                  instance_id: instance.id,
                  bundle_revision_id: cast_uuid(harness["bundle_revision_id"]),
                  manifest_sha256: harness["manifest_sha256"],
                  drift: harness["drift"] || %{},
                  provenance: %{"entries" => provenance},
                  harnesses: %{"reports" => attrs["harnesses"] || []},
                  generated_at: cast_datetime(attrs["generated_at"]),
                  reported_at: now,
                  inserted_at: now,
                  updated_at: now
                }
              ],
              on_conflict:
                {:replace,
                 [
                   :bundle_revision_id,
                   :manifest_sha256,
                   :drift,
                   :provenance,
                   :harnesses,
                   :generated_at,
                   :reported_at,
                   :updated_at
                 ]},
              conflict_target: :instance_id
            )

          {:error, reason} ->
            Repo.rollback(reason)
        end

        %{
          instance_id: instance_id,
          team_id: uuid_text(instance.team_id),
          accepted_at: now,
          registered_worktrees: length(worktrees),
          bundle: current_bundle_summary(instance.team_id)
        }
      end)
    end
  end

  def heartbeat(_attrs, _credential), do: {:error, :unauthorized}

  @spec claim(map(), Credential.t()) :: {:ok, map()} | {:error, term()}
  def claim(attrs, %Credential{kind: :instance_token, instance_id: instance_id}) do
    result =
      Repo.transaction(fn ->
        instance = instance_row!(instance_id)
        # Canonical lock ordering: task (if bound) -> worktree -> run -> claim (R2 Snapshot P1 & DB-order P2).
        # Locking task before worktree matches SnapshotRelay and Admission, preventing any
        # lock-inversion deadlock while guaranteeing task.worktree_id / host_instance_id are
        # revalidated under both the task lock and the physical worktree row lock even when
        # no worktree_claims row exists yet!
        lock_task_for_run!(attrs["owner_run_id"])
        worktree = worktree_row!(instance.id, attrs["local_worktree_id"])
        run = authoritative_run_row!(instance.id, attrs["owner_run_id"])

        if run.state not in @active_run_states, do: Repo.rollback(:run_not_active)
        # The authoritative run decides whether a writer claim is admissible at all.
        if run.access_mode != "writer", do: Repo.rollback(:run_not_writer)
        validate_run_authority!(run, worktree.id, attrs)

        claim = lock_claim(instance.id, worktree.id) || insert_claim!(instance.id, worktree.id)
        owner_run = dump_uuid(attrs["owner_run_id"])
        owner_fence = build_owner_fence(run, attrs)
        reserved? = SymmetryControl.Workrooms.Support.relay_reserved?(instance.id, worktree.id)

        cond do
          reserved? ->
            Repo.rollback(:worktree_claim_conflict)

          # A stop-fenced or switch-owned claim is never overwritten by a turn claim.
          not is_nil(claim.fenced_until_stop_of_run_id) ->
            Repo.rollback(:worktree_claim_conflict)

          not is_nil(claim.active_switch_id) ->
            Repo.rollback(:worktree_claim_conflict)

          is_nil(claim.owner_run_id) or same_claim_owner?(claim, owner_run, owner_fence) ->
            lock_version = (claim.lock_version || 1) + 1
            # Bind harness_session_id on first authoritative writer claim if unset.
            if is_nil(run.harness_session_id) do
              Repo.update_all(
                from(r in "runs", where: r.id == ^run.id and is_nil(r.harness_session_id)),
                set: [harness_session_id: attrs["owner_session_id"], updated_at: now()]
              )
            end

            Repo.update_all(
              from(c in "worktree_claims",
                where: c.instance_id == ^instance.id and c.worktree_id == ^worktree.id
              ),
              set: [
                owner_run_id: owner_run,
                owner_fence: owner_fence,
                fenced_until_stop_of_run_id: nil,
                lock_version: lock_version,
                updated_at: now()
              ]
            )

            ack(
              instance_id,
              worktree.id,
              attrs,
              "writer",
              lock_version,
              if(is_nil(claim.owner_run_id), do: "updated", else: "retained")
            )

          true ->
            Repo.rollback(:worktree_claim_conflict)
        end
      end)

    with {:ok, ack_payload} <- result do
      Query.broadcast_room_state_for_worktree(instance_id, ack_payload.worktree_id)
      {:ok, ack_payload}
    end
  end

  def claim(_attrs, _credential), do: {:error, :unauthorized}

  @spec release(map(), Credential.t()) :: {:ok, map()} | {:error, term()}
  def release(attrs, %Credential{kind: :instance_token, instance_id: instance_id}) do
    result =
      Repo.transaction(fn ->
        instance = instance_row!(instance_id)
        worktree = worktree_row!(instance.id, attrs["local_worktree_id"])
        claim = lock_claim(instance.id, worktree.id)
        owner_run = dump_uuid(attrs["owner_run_id"])

        cond do
          is_nil(claim) ->
            ack(instance_id, worktree.id, attrs, "unclaimed", 1, "released")

          is_nil(claim.owner_run_id) ->
            ack(instance_id, worktree.id, attrs, "unclaimed", claim.lock_version, "released")

          claim.owner_run_id != owner_run ->
            Repo.rollback(:worktree_claim_conflict)

          not release_matches_fence?(claim.owner_fence, attrs) ->
            Repo.rollback(:worktree_claim_conflict)

          # A switch handoff owns this fence; only its stop-proof receipt clears it.
          not is_nil(claim.active_switch_id) or not is_nil(claim.fenced_until_stop_of_run_id) ->
            Repo.rollback(:worktree_claim_conflict)

          true ->
            lock_version = claim.lock_version + 1

            Repo.update_all(
              from(c in "worktree_claims",
                where: c.instance_id == ^instance.id and c.worktree_id == ^worktree.id
              ),
              set: [
                owner_run_id: nil,
                owner_fence: nil,
                fenced_until_stop_of_run_id: nil,
                lock_version: lock_version,
                updated_at: now()
              ]
            )

            ack(instance_id, worktree.id, attrs, "unclaimed", lock_version, "released")
        end
      end)

    with {:ok, ack_payload} <- result do
      Query.broadcast_room_state_for_worktree(instance_id, ack_payload.worktree_id)
      {:ok, ack_payload}
    end
  end

  def release(_attrs, _credential), do: {:error, :unauthorized}

  defp registration_ack(instance_id, worktree_id_bin, instance, attrs, outcome) do
    claim = lock_claim(instance.id, worktree_id_bin)
    state = if claim && claim.owner_run_id, do: "writer", else: "unclaimed"
    lock_version = if claim, do: claim.lock_version, else: 1
    owner = claim && claim.owner_run_id

    %{
      schema_version: @ack_schema,
      instance_id: instance_id,
      worktree_id: uuid_text(worktree_id_bin),
      local_worktree_id: attrs["worktree_id"],
      owner_run_id: if(state == "writer", do: uuid_text(owner)),
      owner_session_id: nil,
      state: state,
      lock_version: lock_version,
      outcome: outcome
    }
  end

  defp insert_worktree!(instance, attrs) do
    now = now()

    %{
      instance_id: instance.id,
      local_worktree_id: attrs["worktree_id"],
      git_dir_fs_id: attrs["git_dir_fs_id"],
      toplevel_fs_id: attrs["toplevel_fs_id"],
      git_common_dir_fs_id: attrs["git_common_dir_fs_id"] || "",
      display_path: attrs["display_path"] || attrs["toplevel"],
      read_only: attrs["read_only"] || %{},
      reported_at: now,
      inserted_at: now,
      updated_at: now
    }
    |> then(&Repo.insert_all("worktrees", [&1], returning: [:id]))
    |> elem(1)
    |> List.first()
    |> Map.fetch!(:id)
  end

  defp update_worktree!(id, existing_read_only, attrs) do
    now = now()
    merged_read_only = preserve_projected_diff_fields(existing_read_only, attrs["read_only"] || %{})

    Repo.update_all(
      from(w in "worktrees", where: w.id == ^id),
      set: [
        display_path: attrs["display_path"] || attrs["toplevel"],
        git_common_dir_fs_id: attrs["git_common_dir_fs_id"] || "",
        read_only: merged_read_only,
        reported_at: now,
        updated_at: now
      ]
    )

    id
  end

  defp identity_matches?(existing, attrs) do
    existing.local_worktree_id == attrs["worktree_id"] and
      existing.git_dir_fs_id == attrs["git_dir_fs_id"] and
      existing.toplevel_fs_id == attrs["toplevel_fs_id"]
  end

  defp instance_row!(instance_id) do
    instance =
      Repo.one(
        from i in "instances",
          join: u in "users",
          on: u.id == i.owner_user_id,
          where: i.id == ^dump_uuid(instance_id),
          select: %{id: i.id, team_id: u.team_id},
          lock: "FOR UPDATE"
      )

    instance || Repo.rollback(:instance_not_found)
  end

  defp worktree_row!(instance_id, local_worktree_id) do
    worktree =
      Repo.one(
        from w in "worktrees",
          where: w.instance_id == ^instance_id and w.local_worktree_id == ^local_worktree_id,
          select: %{id: w.id},
          lock: "FOR UPDATE"
      )

    worktree || Repo.rollback(:worktree_not_found)
  end

  defp lock_task_for_run!(run_id) do
    case dump_uuid(run_id) do
      nil ->
        :ok

      run_bin ->
        task_id =
          Repo.one(
            from r in "runs",
              join: req in "execution_requests",
              on: req.id == r.execution_request_id,
              left_join: wr in "workrooms",
              on: wr.id == req.workroom_id,
              where: r.id == ^run_bin,
              select: coalesce(req.task_id, wr.task_id)
          )

        if task_id do
          _ = Repo.one(from t in "tasks", where: t.id == ^task_id, select: t.id, lock: "FOR UPDATE")
        end

        :ok
    end
  end

  defp authoritative_run_row!(instance_id, run_id) do
    run =
      Repo.one(
        from r in "runs",
          join: req in "execution_requests",
          on: req.id == r.execution_request_id,
          left_join: wr in "workrooms",
          on: wr.id == req.workroom_id,
          left_join: t in "tasks",
          on: t.id == coalesce(req.task_id, wr.task_id),
          left_join: l in "leases",
          on: l.run_id == r.id,
          where: r.id == ^dump_uuid(run_id) and r.instance_id == ^instance_id,
          select: %{
            id: r.id,
            state: r.state,
            access_mode: r.access_mode,
            harness_session_id: r.harness_session_id,
            claim_id: r.claim_id,
            generation: r.generation,
            lease_claim_id: l.claim_id,
            runtime_epoch: l.runtime_epoch,
            lease_expires_at: l.expires_at,
            task_worktree_id: t.worktree_id,
            task_host_instance_id: t.host_instance_id
          },
          lock: fragment("FOR UPDATE OF ?", r)
      )

    run || Repo.rollback(:run_not_found)
  end

  defp validate_run_authority!(run, worktree_id, attrs) do
    # Require a live, unexpired lease bound to the run's active claim_id.
    if is_nil(run.lease_claim_id) or is_nil(run.lease_expires_at) or
         run.lease_claim_id != run.claim_id or
         not DateTime.after?(run.lease_expires_at, now()) do
      Repo.rollback(:worktree_claim_conflict)
    end

    # Fail closed unless the run/task has a bound authoritative worktree that
    # matches this exact physical worktree.
    if is_nil(run.task_worktree_id) or run.task_worktree_id != worktree_id do
      Repo.rollback(:worktree_claim_conflict)
    end

    if not is_nil(run.task_host_instance_id) and
         run.task_host_instance_id !=
           Repo.one(from w in "worktrees", where: w.id == ^worktree_id, select: w.instance_id) do
      Repo.rollback(:worktree_claim_conflict)
    end

    # If the run already recorded an authoritative harness_session_id, the
    # caller's owner_session_id must match it verbatim.
    if is_binary(run.harness_session_id) and run.harness_session_id != "" and
         run.harness_session_id != attrs["owner_session_id"] do
      Repo.rollback(:worktree_claim_conflict)
    end

    # Require complete, exact caller fence components + physical launch_id.
    if not is_binary(attrs["claim_id"]) or dump_uuid(attrs["claim_id"]) != run.claim_id do
      Repo.rollback(:worktree_claim_conflict)
    end

    if not is_integer(attrs["generation"]) or attrs["generation"] != run.generation do
      Repo.rollback(:worktree_claim_conflict)
    end

    if not is_integer(attrs["runtime_epoch"]) or attrs["runtime_epoch"] != run.runtime_epoch do
      Repo.rollback(:worktree_claim_conflict)
    end

    if not is_binary(attrs["launch_id"]) or String.trim(attrs["launch_id"]) == "" do
      Repo.rollback(:worktree_claim_conflict)
    end

    :ok
  end

  # Bind owner_fence to the full authoritative fence tuple (claim_id, generation,
  # runtime_epoch) so `Runs.record_stop_proof/3` accepts the exact same fence,
  # plus owner_session_id and optional physical launch_id.
  defp build_owner_fence(run, attrs) do
    receipt_id =
      case attrs["receipt_id"] do
        id when is_binary(id) ->
          trimmed = String.trim(id)
          if trimmed == "", do: nil, else: trimmed

        _ ->
          nil
      end

    %{
      "claim_id" => uuid_text(run.claim_id),
      "generation" => run.generation,
      "runtime_epoch" => run.runtime_epoch,
      "owner_session_id" => attrs["owner_session_id"],
      "launch_id" => attrs["launch_id"],
      "receipt_id" => receipt_id || attrs["launch_id"] || "rcpt-" <> uuid_text(run.id)
    }
  end

  defp preserve_projected_diff_fields(existing, incoming) when is_map(existing) and is_map(incoming) do
    preserved = Map.take(existing, ["diff_stat", "patch_preview"])
    Map.merge(preserved, incoming)
  end

  defp preserve_projected_diff_fields(_existing, incoming), do: incoming

  defp same_claim_owner?(claim, owner_run, owner_fence) do
    claim.owner_run_id == owner_run and claim.owner_fence == owner_fence
  end

  defp release_matches_fence?(%{} = fence, attrs) do
    stop_proof = attrs["stop_proof"] || %{}
    proof_launch = stop_proof["launch_id"]
    receipt_id = stop_proof["receipt_id"]
    fence_receipt_id = fence["receipt_id"]
    receipt_matches? = is_nil(fence_receipt_id) or fence_receipt_id == "" or fence_receipt_id == receipt_id

    is_binary(receipt_id) and String.trim(receipt_id) != "" and
      is_binary(proof_launch) and String.trim(proof_launch) != "" and
      receipt_matches? and
      attrs["launch_id"] == proof_launch and
      fence["owner_session_id"] == attrs["owner_session_id"] and
      fence["claim_id"] == attrs["claim_id"] and
      fence["generation"] == attrs["generation"] and
      fence["runtime_epoch"] == attrs["runtime_epoch"] and
      fence["launch_id"] == proof_launch
  end

  defp release_matches_fence?(_fence, _attrs), do: false

  # A heartbeat may only cite a bundle revision this team published, so a
  # replacement enrollment can never persist foreign or nonexistent provenance.
  defp validate_bundle_reference(_team_id, nil), do: :ok

  defp validate_bundle_reference(team_id, revision_id) do
    case dump_uuid(revision_id) do
      nil ->
        {:error, :bundle_revision_not_found}

      revision ->
        if Repo.one(
             from r in "harness_bundle_revisions",
               where: r.id == ^revision and r.team_id == ^team_id,
               select: r.id
           ) do
          :ok
        else
          {:error, :bundle_revision_not_found}
        end
    end
  end

  defp lock_claim(instance_id, worktree_id) do
    Repo.one(
      from c in "worktree_claims",
        where: c.instance_id == ^instance_id and c.worktree_id == ^worktree_id,
        select: %{
          owner_run_id: c.owner_run_id,
          owner_fence: c.owner_fence,
          active_switch_id: c.active_switch_id,
          fenced_until_stop_of_run_id: c.fenced_until_stop_of_run_id,
          lock_version: c.lock_version
        },
        lock: "FOR UPDATE"
    )
  end

  defp insert_claim!(instance_id, worktree_id) do
    now = now()

    Repo.insert_all("worktree_claims", [
      %{
        instance_id: instance_id,
        worktree_id: worktree_id,
        owner_run_id: nil,
        owner_fence: nil,
        lock_version: 1,
        inserted_at: now,
        updated_at: now
      }
    ])

    %{
      owner_run_id: nil,
      owner_fence: nil,
      active_switch_id: nil,
      fenced_until_stop_of_run_id: nil,
      lock_version: 1
    }
  end

  defp ack(instance_id, worktree_id, attrs, state, lock_version, outcome) do
    %{
      schema_version: @ack_schema,
      instance_id: instance_id,
      worktree_id: uuid_text(worktree_id),
      local_worktree_id: attrs["local_worktree_id"] || attrs["worktree_id"],
      owner_run_id: if(state == "writer", do: attrs["owner_run_id"]),
      owner_session_id: if(state == "writer", do: attrs["owner_session_id"]),
      state: state,
      lock_version: lock_version,
      outcome: outcome
    }
  end

  defp current_bundle_summary(team_id) do
    from(r in "harness_bundle_revisions",
      where: r.team_id == ^team_id and not is_nil(r.manifest_sha256),
      order_by: [desc: r.revision],
      limit: 1,
      select: %{revision_id: r.id, revision: r.revision, manifest_sha256: r.manifest_sha256}
    )
    |> Repo.one()
    |> case do
      nil -> nil
      bundle -> Map.update!(bundle, :revision_id, &uuid_text/1)
    end
  end

  defp same_instance(value, instance_id), do: if(value == instance_id, do: :ok, else: {:error, :instance_mismatch})

  defp cast_datetime(nil), do: nil

  defp cast_datetime(value) when is_binary(value) do
    case DateTime.from_iso8601(value) do
      {:ok, parsed, _offset} -> parsed
      _other -> nil
    end
  end

  defp cast_datetime(value), do: value

  defp cast_uuid(nil), do: nil
  defp cast_uuid(value), do: dump_uuid(value)
  defp dump_uuid(nil), do: nil
  defp dump_uuid(<<_::128>> = value), do: value

  defp dump_uuid(value) do
    case Ecto.UUID.dump(value) do
      {:ok, binary} -> binary
      :error -> nil
    end
  end

  defp uuid_text(<<_::128>> = value), do: Ecto.UUID.load!(value)
  defp uuid_text(value), do: value
  defp now, do: DateTime.utc_now()
end
