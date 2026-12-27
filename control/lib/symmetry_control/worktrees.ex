defmodule SymmetryControl.Worktrees do
  @moduledoc """
  Physical worktree registration, heartbeat bookkeeping, and the single-writer
  claim keyed by `(instance_id, worktree_id)`.

  Registration collapses every caller path alias onto one Control row because the
  daemon submits host filesystem identity, not a path. Writer occupancy is created
  only by bound admission and released only by the same Run's durable stop fact
  (`StopProof` or verified `NoLaunchStop`).
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Predicates
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID
  alias SymmetryControl.Worktrees.WriterLock

  @type register_error ::
          :unauthorized
          | :instance_mismatch
          | :worktree_identity_conflict
          | :worktree_not_found

  @ack_schema "symmetry.v2.worktree_ack"
  @max_reconcile_entries 64

  @spec register(map(), Credential.t()) ::
          {:ok, {:created | :updated, map()}} | {:error, register_error()}
  def register(attrs, %Credential{kind: :instance_token, instance_id: instance_id}) do
    with :ok <- same_instance(attrs["instance_id"], instance_id) do
      Repo.transaction(fn ->
        # R2-P2-01: Read instance metadata with `FOR KEY SHARE` (never `FOR UPDATE` before
        # `worktrees`!) so `register/2` and `heartbeat/2` NEVER form an `instances <-> worktrees`
        # lock cycle with `claim/2` and `release/2` (which lock `worktrees` then `instances`)!
        instance = instance_row_shared!(instance_id)

        # R2-P2-01: Concurrent first registration uses `ON CONFLICT DO NOTHING` (with NO
        # conflict_target so ANY unique index on `(instance_id, git_dir_fs_id | toplevel_fs_id |
        # local_worktree_id)` is handled cleanly without an unhandled unique-constraint crash!),
        # then locks all matching worktree rows in ONE canonical `ORDER BY id ASC` order!
        case try_insert_worktree(instance, attrs) do
          {:inserted, worktree_id} ->
            {:created, registration_ack(instance_id, worktree_id, instance, attrs, "created")}

          :conflict ->
            matches = lock_matching_worktrees!(instance.id, attrs)

            case matches do
              [existing] ->
                if identity_matches?(existing, attrs) do
                  worktree_id = update_worktree!(existing, attrs)
                  {:updated, registration_ack(instance_id, worktree_id, instance, attrs, "updated")}
                else
                  Repo.rollback(:worktree_identity_conflict)
                end

              _other ->
                Repo.rollback(:worktree_identity_conflict)
            end
        end
      end)
    end
  end

  def register(_attrs, _credential), do: {:error, :unauthorized}

  @spec heartbeat(map(), Credential.t()) :: {:ok, map()} | {:error, term()}
  def heartbeat(attrs, %Credential{kind: :instance_token, instance_id: instance_id}) do
    with :ok <- same_instance(attrs["instance_id"], instance_id) do
      Repo.transaction(fn ->
        # R2-P2-01: Acquire `worktrees FOR UPDATE` in ONE canonical `ORDER BY id ASC` order
        # (identical to `register/2`!) BEFORE updating `instances.last_heartbeat_at`, matching the
        # canonical `task -> worktree -> claim -> instance` global lock order across ALL four
        # functions (`register`, `heartbeat`, `claim`, `release`) with ZERO cycles!
        instance = instance_row_shared!(instance_id)
        now = now()
        worktrees = attrs["worktrees"] || []
        incoming_by_local = Map.new(worktrees, fn entry -> {entry["local_worktree_id"], entry} end)
        local_ids = Map.keys(incoming_by_local)

        locked_rows =
          Repo.all(
            from(w in "worktrees",
              where: w.instance_id == ^instance.id,
              order_by: [asc: w.id],
              select: %{id: w.id, local_worktree_id: w.local_worktree_id},
              lock: "FOR UPDATE"
            )
          )

        locked_local_ids = MapSet.new(locked_rows, & &1.local_worktree_id)

        if Enum.any?(local_ids, &(not MapSet.member?(locked_local_ids, &1))),
          do: Repo.rollback(:worktree_not_registered)

        Enum.each(locked_rows, fn existing ->
          case Map.fetch(incoming_by_local, existing.local_worktree_id) do
            {:ok, entry} ->
              Repo.update_all(
                from(w in "worktrees", where: w.id == ^existing.id),
                set: [read_only: entry["read_only"] || %{}, reported_at: now, updated_at: now]
              )

            :error ->
              :ok
          end
        end)

        harness = attrs["harness"] || %{}
        provenance = harness["provenance"] || %{}

        case validate_bundle_reference(instance.team_id, harness["bundle_revision_id"]) do
          :ok ->
            Repo.update_all(
              from(i in "instances", where: i.id == ^instance.id),
              set: [last_heartbeat_at: now, updated_at: now]
            )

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

        reconcile = reconcile_worktrees!(instance, locked_rows, incoming_by_local, now)

        ack = %{
          instance_id: instance_id,
          team_id: uuid_text(instance.team_id),
          accepted_at: now,
          registered_worktrees: length(worktrees),
          bundle: current_bundle_summary(instance.team_id)
        }

        if reconcile == [], do: ack, else: Map.put(ack, :reconcile, reconcile)
      end)
    end
  end

  def heartbeat(_attrs, _credential), do: {:error, :unauthorized}

  # Heartbeat never clears a claim, stops a Run or writes proof. It only records
  # a durable reconcile request when the reported local claim diverges from the
  # authoritative derived occupancy, and resolves that request on agreement.
  defp reconcile_worktrees!(instance, locked_rows, incoming_by_local, now) do
    Enum.each(locked_rows, fn row ->
      case Map.get(incoming_by_local, row.local_worktree_id) do
        nil ->
          case Predicates.occupied_owner(instance.id, row.id) do
            {:ok, nil} ->
              resolve_reconcile!(instance.id, row.id, now)

            {:ok, owner} when is_binary(owner) ->
              upsert_reconcile!(
                instance.id,
                row,
                "control_occupied_daemon_unclaimed",
                nil,
                owner,
                now
              )

            _other ->
              :ok
          end

        entry ->
          claim = entry["claim"] || %{}
          reported_state = claim["state"] || "unclaimed"
          reported_owner = if reported_state == "writer", do: reported_owner(claim["owner_run_id"])

          case {Predicates.occupied_owner(instance.id, row.id), reported_state} do
            {{:ok, nil}, "unclaimed"} ->
              resolve_reconcile!(instance.id, row.id, now)

            {{:ok, nil}, "writer"} ->
              upsert_reconcile!(
                instance.id,
                row,
                "daemon_claimed_control_unoccupied",
                reported_owner,
                nil,
                now
              )

            {{:ok, authoritative}, "unclaimed"} when is_binary(authoritative) ->
              upsert_reconcile!(
                instance.id,
                row,
                "control_occupied_daemon_unclaimed",
                nil,
                authoritative,
                now
              )

            {{:ok, authoritative}, "writer"} when is_binary(authoritative) ->
              if reported_owner == authoritative do
                resolve_reconcile!(instance.id, row.id, now)
              else
                upsert_reconcile!(
                  instance.id,
                  row,
                  "owner_mismatch",
                  reported_owner,
                  authoritative,
                  now
                )
              end

            _other ->
              :ok
          end
      end
    end)

    Repo.all(
      from(q in "worktree_reconcile_requests",
        where: q.instance_id == ^instance.id and is_nil(q.resolved_at),
        order_by: [asc: q.worktree_id],
        limit: @max_reconcile_entries,
        select: %{
          local_worktree_id: q.local_worktree_id,
          reason: q.reason,
          authoritative_owner_run_id: q.authoritative_owner_run_id,
          reported_owner_run_id: q.reported_owner_run_id
        }
      )
    )
    |> Enum.map(fn row ->
      %{
        local_worktree_id: row.local_worktree_id,
        reason: row.reason,
        authoritative_owner_run_id: uuid_text(row.authoritative_owner_run_id),
        reported_owner_run_id: uuid_text(row.reported_owner_run_id)
      }
    end)
  end

  defp reported_owner(nil), do: nil

  defp reported_owner(value) when is_binary(value) do
    case UUID.cast(value) do
      {:ok, uuid} -> uuid
      :error -> value
    end
  end

  defp reported_owner(_value), do: nil

  defp upsert_reconcile!(instance_id, row, reason, reported_owner, authoritative_owner, now) do
    Repo.insert_all(
      "worktree_reconcile_requests",
      [
        %{
          instance_id: instance_id,
          worktree_id: row.id,
          local_worktree_id: row.local_worktree_id,
          reason: reason,
          reported_owner_run_id: UUID.dump_or_nil(reported_owner),
          authoritative_owner_run_id: UUID.dump_or_nil(authoritative_owner),
          requested_at: now,
          resolved_at: nil
        }
      ],
      on_conflict:
        {:replace,
         [
           :local_worktree_id,
           :reason,
           :reported_owner_run_id,
           :authoritative_owner_run_id,
           :resolved_at
         ]},
      conflict_target: [:instance_id, :worktree_id]
    )

    :ok
  end

  defp resolve_reconcile!(instance_id, worktree_id, now) do
    Repo.update_all(
      from(q in "worktree_reconcile_requests",
        where:
          q.instance_id == ^instance_id and q.worktree_id == ^worktree_id and
            is_nil(q.resolved_at)
      ),
      set: [resolved_at: now]
    )

    :ok
  end

  @spec release(map(), Credential.t()) :: {:ok, map()} | {:error, term()}
  def release(attrs, %Credential{kind: :instance_token, instance_id: instance_id} = credential) do
    with {:ok, worktree_id} <- resolve_worktree_id(instance_id, attrs),
         {:ok, result} <- WriterLock.release!(worktree_id, credential, attrs) do
      ack_payload = ack(instance_id, worktree_id, attrs, "unclaimed", result.lock_version, "released")
      {:ok, ack_payload}
    else
      {:error, reason} -> {:error, wire_error(reason)}
    end
  end

  def release(_attrs, _credential), do: {:error, :unauthorized}

  @spec no_launch_stop(map(), Credential.t()) :: {:ok, map()} | {:error, term()}
  def no_launch_stop(attrs, %Credential{kind: :instance_token, instance_id: instance_id} = credential) do
    with {:ok, worktree_id} <- resolve_worktree_id(instance_id, attrs),
         {:ok, result} <- WriterLock.no_launch_stop!(worktree_id, credential, attrs) do
      ack_payload = ack(instance_id, worktree_id, attrs, "unclaimed", result.lock_version, "released")
      {:ok, ack_payload}
    else
      {:error, reason} -> {:error, wire_error(reason)}
    end
  end

  def no_launch_stop(_attrs, _credential), do: {:error, :unauthorized}

  defp resolve_worktree_id(instance_id, attrs) do
    local_worktree_id = attrs["local_worktree_id"]
    instance_bin = dump_uuid(instance_id)

    case Repo.one(
           from(w in "worktrees",
             where: w.instance_id == ^instance_bin and w.local_worktree_id == ^local_worktree_id,
             select: w.id
           )
         ) do
      nil -> {:error, :worktree_not_found}
      id -> {:ok, uuid_text(id)}
    end
  end

  # Every release/no-launch refusal keeps its documented wire code. There is no
  # catch-all collapse to a generic worktree conflict.
  defp wire_error(:worktree_not_found), do: :worktree_not_found
  defp wire_error(:worktree_not_registered), do: :worktree_not_registered
  defp wire_error(:unauthorized), do: :unauthorized
  defp wire_error(:unproven_stop), do: :unproven_stop
  defp wire_error(:stop_proof_mismatch), do: :stop_proof_mismatch
  defp wire_error(:idempotency_conflict), do: :idempotency_conflict
  defp wire_error(:worktree_claim_not_found), do: :worktree_claim_not_found
  defp wire_error(:worktree_claim_not_owned), do: :worktree_claim_not_owned
  defp wire_error(:switch_in_progress), do: :switch_in_progress
  defp wire_error(:ownership_lost), do: :ownership_lost
  defp wire_error(:host_instance_mismatch), do: :host_instance_mismatch
  defp wire_error(:worktree_claimed), do: :worktree_claimed
  defp wire_error(:run_not_active), do: :run_not_active
  defp wire_error(:run_not_writer), do: :run_not_writer
  defp wire_error(:credential_revoked), do: :credential_revoked
  defp wire_error(:cutover_drain_active), do: :cutover_drain_active
  defp wire_error(:cutover_drain_state_missing), do: :cutover_drain_state_missing
  defp wire_error(:binding_mismatch), do: :binding_mismatch

  defp registration_ack(instance_id, worktree_id_bin, instance, attrs, outcome) do
    claim = WriterLock.lock!(instance.id, worktree_id_bin)
    state = if claim && claim.owner_run_id, do: "writer", else: "unclaimed"
    lock_version = if claim, do: claim.lock_version, else: 1
    owner = claim && claim.owner_run_id

    %{
      schema_version: @ack_schema,
      instance_id: instance_id,
      worktree_id: uuid_text(worktree_id_bin),
      local_worktree_id: attrs["worktree_id"],
      owner_run_id: if(state == "writer", do: uuid_text(owner)),
      state: state,
      lock_version: lock_version,
      outcome: outcome
    }
  end

  defp try_insert_worktree(instance, attrs) do
    now = now()

    row = %{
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

    case Repo.insert_all("worktrees", [row], on_conflict: :nothing, returning: [:id]) do
      {1, [%{id: id}]} -> {:inserted, id}
      {0, _rows} -> :conflict
    end
  end

  defp lock_matching_worktrees!(instance_bin, attrs) do
    Repo.all(
      from w in "worktrees",
        where:
          w.instance_id == ^instance_bin and
            (w.git_dir_fs_id == ^attrs["git_dir_fs_id"] or
               w.toplevel_fs_id == ^attrs["toplevel_fs_id"] or
               w.local_worktree_id == ^attrs["worktree_id"]),
        order_by: [asc: w.id],
        select: %{
          id: w.id,
          local_worktree_id: w.local_worktree_id,
          git_dir_fs_id: w.git_dir_fs_id,
          toplevel_fs_id: w.toplevel_fs_id,
          display_path: w.display_path,
          git_common_dir_fs_id: w.git_common_dir_fs_id
        },
        lock: "FOR UPDATE"
    )
  end

  defp update_worktree!(existing, attrs) do
    now = now()
    display_path = attrs["display_path"] || attrs["toplevel"]
    git_common_dir_fs_id = attrs["git_common_dir_fs_id"] || ""

    metadata_changed? =
      existing.display_path != display_path or
        existing.git_common_dir_fs_id != git_common_dir_fs_id

    updates =
      [
        set: [
          display_path: display_path,
          git_common_dir_fs_id: git_common_dir_fs_id,
          read_only: attrs["read_only"] || %{},
          reported_at: now,
          updated_at: now
        ]
      ] ++ if(metadata_changed?, do: [inc: [registration_version: 1]], else: [])

    Repo.update_all(
      from(w in "worktrees", where: w.id == ^existing.id),
      updates
    )

    existing.id
  end

  defp identity_matches?(existing, attrs) do
    existing.local_worktree_id == attrs["worktree_id"] and
      existing.git_dir_fs_id == attrs["git_dir_fs_id"] and
      existing.toplevel_fs_id == attrs["toplevel_fs_id"]
  end

  # R2-P2-01: Use `FOR KEY SHARE` for instance lookup/existence checks (compatible with
  # PostgreSQL FK checks and `UPDATE instances SET last_heartbeat_at = ...` `FOR NO KEY UPDATE`
  # without ever conflicting with `worktrees FOR UPDATE` across concurrent transactions!).
  defp instance_row_shared!(instance_id) do
    instance =
      Repo.one(
        from i in "instances",
          join: u in "users",
          on: u.id == i.owner_user_id,
          where: i.id == ^dump_uuid(instance_id),
          select: %{id: i.id, team_id: u.team_id},
          lock: "FOR KEY SHARE"
      )

    instance || Repo.rollback(:instance_not_found)
  end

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

  defp ack(instance_id, worktree_id, attrs, state, lock_version, outcome) do
    %{
      schema_version: @ack_schema,
      instance_id: instance_id,
      worktree_id: uuid_text(worktree_id),
      local_worktree_id: attrs["local_worktree_id"] || attrs["worktree_id"],
      owner_run_id: if(state == "writer", do: attrs["owner_run_id"]),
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

  defp cast_uuid(value), do: UUID.dump_or_nil(value)
  defp dump_uuid(value), do: UUID.dump_or_nil(value)

  defp uuid_text(value), do: UUID.string(value)
  defp now, do: DateTime.utc_now()
end
