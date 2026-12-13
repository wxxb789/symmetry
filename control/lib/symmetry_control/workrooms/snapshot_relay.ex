defmodule SymmetryControl.Workrooms.SnapshotRelay do
  @moduledoc """
  Consented candidate-bound worktree snapshot relay (`Human A -> Human B` fallback).

  Stages an immutable scanned Git candidate (`candidate_oid`, `file_manifest_sha256`,
  target instance, 5m expiry), binds driver consent strictly to that immutable tuple,
  and rebinds `tasks.host_instance_id` + fences Instance A's stale claim only after
  Instance B verifies exact `candidate_oid` readback.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.Driver
  alias SymmetryControl.Workrooms.EventLog
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.Support

  @default_ttl_seconds 300

  @spec stage_candidate(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def stage_candidate(task_id, %Credential{kind: :instance_token, instance_id: source_instance_id} = credential, attrs) do
    candidate_oid = Support.attr(attrs, :candidate_oid)
    manifest_sha = Support.attr(attrs, :file_manifest_sha256)
    target_instance_id = Support.attr(attrs, :target_instance_id)
    manifest = Support.attr(attrs, :manifest, %{})
    excluded_paths = Support.attr(attrs, :excluded_paths, [])

    cond do
      not valid_oid?(candidate_oid) ->
        {:error, :invalid_candidate_oid}

      not valid_sha256?(manifest_sha) ->
        {:error, :invalid_manifest_digest}

      not match?({:ok, _}, Support.cast_uuid(target_instance_id)) ->
        {:error, :invalid_target_instance}

      not is_map(manifest) ->
        {:error, :invalid_manifest}

      true ->
        Repo.transaction(fn ->
          # Canonical lock ordering: task -> room -> worktree -> claim (New P2).
          {task, room} = Support.lock_task_and_room_by_task!(task_id)
          Driver.authorize_task_member!(task, credential)

          if task.host_instance_id != source_instance_id or is_nil(task.worktree_id) do
            Repo.rollback(:host_instance_mismatch)
          end

          # Lock parent worktree row so absent claim rows cannot race with a first writer.
          lock_worktrees_sorted!([{source_instance_id, task.worktree_id}])

          # Staging requires no active writer holding the worktree claim on source instance.
          claim =
            Repo.one(
              from(c in "worktree_claims",
                where:
                  c.instance_id == type(^source_instance_id, :binary_id) and
                    c.worktree_id == type(^task.worktree_id, :binary_id),
                select: %{
                  owner_run_id: c.owner_run_id,
                  active_switch_id: c.active_switch_id,
                  fenced_until_stop_of_run_id: c.fenced_until_stop_of_run_id
                },
                lock: "FOR UPDATE"
              )
            )

          if claim &&
               (not is_nil(claim.owner_run_id) or not is_nil(claim.active_switch_id) or
                  not is_nil(claim.fenced_until_stop_of_run_id)) do
            Repo.rollback(:worktree_claimed)
          end

          transfer_id = Ecto.UUID.generate()
          ttl = normalize_ttl(Support.attr(attrs, :ttl_seconds))
          expires_at = DateTime.shift(Support.now(), second: ttl)

          Repo.insert_all("worktree_relay_transfers", [
            %{
              id: Ecto.UUID.dump!(transfer_id),
              task_id: Ecto.UUID.dump!(task.id),
              workroom_id: Ecto.UUID.dump!(room.id),
              source_instance_id: Ecto.UUID.dump!(source_instance_id),
              source_worktree_id: Ecto.UUID.dump!(task.worktree_id),
              target_instance_id: Ecto.UUID.dump!(target_instance_id),
              candidate_oid: candidate_oid,
              file_manifest_sha256: manifest_sha,
              manifest: manifest,
              excluded_paths: List.wrap(excluded_paths),
              state: "staged",
              expires_at: expires_at
            }
          ])

          %{
            "transfer_id" => transfer_id,
            "task_id" => task.id,
            "candidate_oid" => candidate_oid,
            "file_manifest_sha256" => manifest_sha,
            "target_instance_id" => target_instance_id,
            "state" => "staged",
            "expires_at" => DateTime.to_iso8601(expires_at)
          }
        end)
    end
  end

  def stage_candidate(_task_id, _credential, _attrs), do: {:error, :unauthorized_credential_class}

  @spec consent(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def consent(transfer_id, %Credential{kind: :user_session} = credential, attrs) do
    candidate_oid = Support.attr(attrs, :candidate_oid)
    manifest_sha = Support.attr(attrs, :file_manifest_sha256)
    target_instance_id = Support.attr(attrs, :target_instance_id)

    result =
      Repo.transaction(fn ->
        transfer_peek = fetch_transfer!(transfer_id)
        # Canonical lock ordering: task -> room -> transfer (New P2).
        {task, room} = Support.lock_task_and_room_by_task!(transfer_peek.task_id)
        Driver.authorize_task_member!(task, credential)
        Support.authorize_driver!(task, credential)
        transfer = lock_transfer!(transfer_id)

        now = Support.now()

        cond do
          task.host_instance_id != transfer.source_instance_id or task.worktree_id != transfer.source_worktree_id ->
            Repo.rollback(:host_instance_mismatch)

          DateTime.after?(now, transfer.expires_at) ->
            Repo.update_all(
              from(t in "worktree_relay_transfers", where: t.id == type(^transfer.id, :binary_id)),
              set: [state: "expired", updated_at: now]
            )

            Repo.rollback(:relay_consent_expired)

          transfer.candidate_oid != candidate_oid or
            transfer.file_manifest_sha256 != manifest_sha or
              transfer.target_instance_id != target_instance_id ->
            Repo.rollback(:relay_candidate_mismatch)

          transfer.state == "consented" ->
            %{replayed: true, transfer_id: transfer.id, state: "consented", event: nil}

          transfer.state != "staged" ->
            Repo.rollback(:relay_invalid_state)

          true ->
            Repo.update_all(
              from(t in "worktree_relay_transfers", where: t.id == type(^transfer.id, :binary_id)),
              set: [
                state: "consented",
                consented_by_user_id: Ecto.UUID.dump!(credential.user_id),
                consented_at: now,
                updated_at: now
              ]
            )

            event =
              EventLog.append!(room, %{
                kind: "relay_state",
                author_kind: "user",
                author_user_id: credential.user_id,
                payload: %{
                  "relay_kind" => "snapshot_transfer",
                  "state" => "consented",
                  "transfer_id" => transfer.id,
                  "candidate_oid" => transfer.candidate_oid,
                  "file_manifest_sha256" => transfer.file_manifest_sha256,
                  "target_instance_id" => transfer.target_instance_id
                }
              })

            %{replayed: false, transfer_id: transfer.id, state: "consented", event: event}
        end
      end)

    with {:ok, receipt} <- result do
      if receipt.event, do: EventLog.broadcast(receipt.event)
      {:ok, receipt}
    end
  end

  def consent(_transfer_id, _credential, _attrs), do: {:error, :unauthorized_credential_class}

  @doc """
  Reads an authorized relay transfer grant so source/target daemons can verify committed
  driver consent (`state == "consented"`, `candidate_oid`, `file_manifest_sha256`, expiry)
  BEFORE exporting or materializing a snapshot (P2-09).
  """
  @spec get_transfer(String.t(), Credential.t()) :: {:ok, map()} | {:error, term()}
  def get_transfer(transfer_id, %Credential{kind: kind} = credential) when kind in [:instance_token, :user_session] do
    case Support.cast_uuid(transfer_id) do
      {:ok, uuid} ->
        row =
          Repo.one(
            from(t in "worktree_relay_transfers",
              where: t.id == type(^uuid, :binary_id),
              select: %{
                id: t.id,
                task_id: t.task_id,
                workroom_id: t.workroom_id,
                source_instance_id: t.source_instance_id,
                source_worktree_id: t.source_worktree_id,
                target_instance_id: t.target_instance_id,
                candidate_oid: t.candidate_oid,
                file_manifest_sha256: t.file_manifest_sha256,
                manifest: t.manifest,
                excluded_paths: t.excluded_paths,
                state: t.state,
                consented_by_user_id: t.consented_by_user_id,
                consented_at: t.consented_at,
                expires_at: t.expires_at,
                verified_target_worktree_id: t.verified_target_worktree_id,
                completed_at: t.completed_at
              }
            )
          )

        cond do
          is_nil(row) ->
            {:error, :relay_not_found}

          not authorize_transfer_reader?(row, credential) ->
            {:error, :unauthorized}

          true ->
            now = Support.now()

            # R3 New P1: Keep `reserved` transfers visible as `reserved` (even past expires_at)
            # so crash recovery / abort / reconcile can settle them cleanly under the fence!
            effective_state =
              if row.state in ["staged", "consented"] and DateTime.after?(now, row.expires_at) do
                "expired"
              else
                row.state
              end

            {:ok,
             %{
               "transfer_id" => Support.uuid_string(row.id),
               "task_id" => Support.uuid_string(row.task_id),
               "workroom_id" => Support.uuid_string(row.workroom_id),
               "source_instance_id" => Support.uuid_string(row.source_instance_id),
               "source_worktree_id" => Support.uuid_string(row.source_worktree_id),
               "source_local_worktree_id" =>
                 Repo.one(
                   from(w in "worktrees",
                     where: w.id == ^row.source_worktree_id,
                     select: w.local_worktree_id
                   )
                 ),
               "target_instance_id" => Support.uuid_string(row.target_instance_id),
               "candidate_oid" => row.candidate_oid,
               "file_manifest_sha256" => row.file_manifest_sha256,
               "manifest" => row.manifest,
               "excluded_paths" => row.excluded_paths,
               "state" => effective_state,
               "consented" => effective_state in ["consented", "reserved"],
               "consented_by_user_id" => Support.uuid_string(row.consented_by_user_id),
               "consented_at" => row.consented_at && DateTime.to_iso8601(row.consented_at),
               "expires_at" => DateTime.to_iso8601(row.expires_at),
               "verified_target_worktree_id" => Support.uuid_string(row.verified_target_worktree_id),
               "completed_at" => row.completed_at && DateTime.to_iso8601(row.completed_at)
             }}
        end

      :error ->
        {:error, :relay_not_found}
    end
  end

  def get_transfer(_transfer_id, _credential), do: {:error, :unauthorized_credential_class}

  @doc """
  Accepts a daemon-reported live worktree Diff projection (`branch`, `head`, `dirty`,
  `changed_paths`, scrubbed `diff_stat`, scrubbed `patch_preview`), persists it into
  `worktrees.read_only` for the bound task worktree, and broadcasts `room:diff_updated`
  to connected Workroom Channel subscribers (P2-09).
  """
  @spec report_diff_projection(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def report_diff_projection(task_id, %Credential{kind: :instance_token, instance_id: instance_id} = credential, attrs) do
    run_id = Support.attr(attrs, :run_id)
    worktree_id = Support.attr(attrs, :worktree_id)
    local_worktree_id = Support.attr(attrs, :local_worktree_id) || Support.attr(attrs, :physical_worktree_id)
    launch_id = Support.attr(attrs, :launch_id)
    receipt_id = Support.attr(attrs, :receipt_id)
    head = Support.attr(attrs, :head, "")
    branch = Support.attr(attrs, :branch, "")
    dirty = Support.attr(attrs, :dirty, false)
    changed_paths = Support.attr(attrs, :changed_paths, 0)
    diff_stat = Support.attr(attrs, :diff_stat)
    patch_preview = Support.attr(attrs, :patch_preview)

    cond do
      not is_binary(run_id) or run_id == "" or not match?({:ok, _}, Support.cast_uuid(run_id)) ->
        {:error, :invalid_diff_projection}

      not is_nil(worktree_id) and worktree_id != "" and not match?({:ok, _}, Support.cast_uuid(worktree_id)) ->
        {:error, :invalid_diff_projection}

      not is_binary(local_worktree_id) or local_worktree_id == "" or byte_size(local_worktree_id) > 256 ->
        {:error, :invalid_diff_projection}

      not is_binary(launch_id) or launch_id == "" or byte_size(launch_id) > 256 ->
        {:error, :invalid_diff_projection}

      not is_binary(receipt_id) or receipt_id == "" or byte_size(receipt_id) > 256 ->
        {:error, :invalid_diff_projection}

      not is_binary(head) or not (head == "" or valid_oid?(head)) ->
        {:error, :invalid_diff_projection}

      not is_binary(branch) or byte_size(branch) > 256 ->
        {:error, :invalid_diff_projection}

      not is_boolean(dirty) ->
        {:error, :invalid_diff_projection}

      not is_integer(changed_paths) or changed_paths < 0 or changed_paths > 1_000_000 ->
        {:error, :invalid_diff_projection}

      not is_nil(diff_stat) and not is_binary(diff_stat) ->
        {:error, :invalid_diff_projection}

      not is_nil(patch_preview) and not is_binary(patch_preview) ->
        {:error, :invalid_diff_projection}

      true ->
        result =
          Repo.transaction(fn ->
            {task, room} = Support.lock_task_and_room_by_task!(task_id)
            Driver.authorize_task_member!(task, credential)

            if task.host_instance_id != instance_id or is_nil(task.worktree_id) do
              Repo.rollback(:host_instance_mismatch)
            end

            if is_binary(worktree_id) and worktree_id != "" and worktree_id != task.worktree_id do
              Repo.rollback(:ownership_lost)
            end

            lock_worktrees_sorted!([{instance_id, task.worktree_id}])

            stored_local_wt =
              Repo.one(
                from(w in "worktrees",
                  where:
                    w.id == type(^Support.uuid!(task.worktree_id), :binary_id) and
                      w.instance_id == type(^Support.uuid!(instance_id), :binary_id),
                  select: w.local_worktree_id
                )
              )

            if not (is_binary(stored_local_wt) and stored_local_wt != "" and local_worktree_id == stored_local_wt) do
              Repo.rollback(:ownership_lost)
            end

            claim = lock_claim(instance_id, task.worktree_id)
            authorize_diff_writer!(task.id, instance_id, claim, run_id, launch_id, receipt_id)
            now = Support.now()

            read_only =
              %{
                "branch" => branch,
                "head" => head,
                "dirty" => dirty,
                "changed_paths" => changed_paths
              }
              |> maybe_put_run_id(run_id)
              |> maybe_put_truncated("diff_stat", diff_stat, 8_192)
              |> maybe_put_truncated("patch_preview", patch_preview, 8_192)

            Repo.update_all(
              from(w in "worktrees",
                where:
                  w.id == type(^Support.uuid!(task.worktree_id), :binary_id) and
                    w.instance_id == type(^Support.uuid!(instance_id), :binary_id)
              ),
              set: [read_only: read_only, reported_at: now, updated_at: now]
            )

            projection = Map.put(read_only, "reported_at", DateTime.to_iso8601(now))

            %{
              "task_id" => task.id,
              "workroom_id" => room.id,
              "worktree_id" => task.worktree_id,
              "diff" => projection
            }
          end)

        with {:ok, payload} <- result do
          broadcast_diff(payload)
          {:ok, payload}
        end
    end
  end

  def report_diff_projection(_task_id, _credential, _attrs), do: {:error, :unauthorized_credential_class}

  # P2-02: Re-read the committed Diff under the ordered projection lock so `room:diff_updated`
  # carries a `projection_version` comparable with join snapshots and `room:state_updated`. A relay
  # may rebind the task between commit and this read: a former worktree's Diff is then suppressed
  # so it can never be stamped newer than the current binding's projection.
  defp broadcast_diff(payload) do
    read =
      Query.ordered_projection_read(payload["workroom_id"], fn version ->
        if bound_worktree_id(payload["task_id"]) == Support.uuid_string(payload["worktree_id"]) do
          {version, Query.worktree_diff_projection(payload["worktree_id"])}
        else
          {version, nil}
        end
      end)

    case read do
      {:ok, {version, diff}} when is_map(diff) ->
        SymmetryControlWeb.Endpoint.broadcast(
          "workroom:" <> payload["workroom_id"],
          "room:diff_updated",
          Map.merge(payload, %{"diff" => diff, "projection_version" => version})
        )

      _ ->
        :ok
    end
  end

  defp bound_worktree_id(task_id) do
    from(t in "tasks", where: t.id == type(^Support.uuid!(task_id), :binary_id), select: t.worktree_id)
    |> Repo.one()
    |> Support.uuid_string()
  end

  defp authorize_diff_writer!(task_id, instance_id, claim, run_id, launch_id, receipt_id) do
    run_bin = Ecto.UUID.dump!(Support.uuid!(run_id))

    run_row =
      Repo.one(
        from(r in "runs",
          join: e in "execution_requests",
          on: e.id == r.execution_request_id,
          left_join: wr in "workrooms",
          on: wr.id == e.workroom_id,
          where:
            r.id == ^run_bin and
              r.instance_id == type(^instance_id, :binary_id) and
              coalesce(e.task_id, wr.task_id) == type(^task_id, :binary_id),
          select: %{id: r.id, access_mode: r.access_mode}
        )
      )

    if is_nil(run_row) do
      Repo.rollback(:ownership_lost)
    end

    if run_row.access_mode != "writer" do
      Repo.rollback(:ownership_lost)
    end

    # P1-01: Fence PUT /tasks/:task_id/diff strictly to the locked active writer claim!
    # Never allow missing/empty run_id, unclaimed fallback, readonly turns, or a mismatched
    # launch/receipt incarnation to overwrite an active or post-release Diff projection.
    cond do
      is_nil(claim) ->
        Repo.rollback(:ownership_lost)

      claim && not is_nil(claim.owner_run_id) ->
        if claim.owner_run_id != run_bin do
          Repo.rollback(:ownership_lost)
        end

        verify_diff_incarnation!(claim.owner_fence, launch_id, receipt_id)

      claim && not is_nil(claim.fenced_until_stop_of_run_id) ->
        if claim.fenced_until_stop_of_run_id != run_bin do
          Repo.rollback(:ownership_lost)
        end

        verify_diff_incarnation!(claim.owner_fence, launch_id, receipt_id)

      true ->
        Repo.rollback(:ownership_lost)
    end

    :ok
  end

  defp verify_diff_incarnation!(fence, launch_id, receipt_id) do
    fence = fence || %{}
    fence_launch = fence["launch_id"]
    fence_receipt = fence["receipt_id"]

    if not is_binary(fence_launch) or fence_launch == "" or launch_id != fence_launch do
      Repo.rollback(:ownership_lost)
    end

    if not is_binary(fence_receipt) or fence_receipt == "" or receipt_id != fence_receipt do
      Repo.rollback(:ownership_lost)
    end

    :ok
  end

  defp maybe_put_run_id(map, run_id) when is_binary(run_id) and run_id != "" do
    Map.put(map, "run_id", run_id)
  end

  defp maybe_put_run_id(map, _), do: map

  defp maybe_put_truncated(map, key, value, limit) when is_binary(value) and value != "" do
    Map.put(map, key, Support.truncate_utf8_bytes(value, limit))
  end

  defp maybe_put_truncated(map, _key, _value, _limit), do: map

  @doc """
  Pre-commit Control reservation for destination import (R3 New P1).
  Locks task -> room -> transfer -> sorted worktrees -> sorted claims, validates
  consent, expiry, source binding, destination ownership, and both claim rows
  BEFORE the destination daemon touches any local file, transitioning `consented` -> `reserved`
  and storing `verified_target_worktree_id`.
  """
  @spec reserve_transfer(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def reserve_transfer(
        transfer_id,
        %Credential{kind: :instance_token, instance_id: target_instance_id} = credential,
        attrs
      ) do
    target_worktree_id = Support.attr(attrs, :target_worktree_id)

    Repo.transaction(fn ->
      transfer_peek = fetch_transfer!(transfer_id)
      {task, _room} = Support.lock_task_and_room_by_task!(transfer_peek.task_id)
      Driver.authorize_task_member!(task, credential)
      transfer = lock_transfer!(transfer_id)
      now = Support.now()

      cond do
        transfer.target_instance_id != target_instance_id ->
          Repo.rollback(:unauthorized)

        transfer.state == "reserved" and transfer.verified_target_worktree_id == target_worktree_id and
            not DateTime.after?(now, transfer.expires_at) ->
          %{
            "replayed" => true,
            "transfer_id" => transfer.id,
            "state" => "reserved",
            "target_worktree_id" => target_worktree_id
          }

        transfer.state != "consented" ->
          Repo.rollback(:relay_consent_required)

        DateTime.after?(now, transfer.expires_at) ->
          Repo.rollback(:relay_consent_expired)

        task.host_instance_id != transfer.source_instance_id or task.worktree_id != transfer.source_worktree_id ->
          Repo.rollback(:host_instance_mismatch)

        not match?({:ok, _}, Support.cast_uuid(target_worktree_id)) ->
          Repo.rollback(:worktree_not_found)

        not destination_worktree_owned?(target_instance_id, target_worktree_id) ->
          Repo.rollback(:worktree_not_found)

        true ->
          pairs =
            [
              {transfer.source_instance_id, transfer.source_worktree_id},
              {target_instance_id, target_worktree_id}
            ]
            |> Enum.uniq_by(fn {_inst, wt_id} -> wt_id end)
            |> Enum.sort_by(fn {_inst, wt_id} -> wt_id end)

          lock_worktrees_sorted!(pairs)

          # R3 New P1: Forbid overlapping active reservations on either source or target worktree!
          Enum.each(pairs, fn {inst_id, wt_id} ->
            if Support.relay_reserved?(inst_id, wt_id, transfer.id), do: Repo.rollback(:worktree_claimed)
          end)

          Enum.each(pairs, fn {inst_id, wt_id} ->
            claim = lock_claim(inst_id, wt_id)

            if claim &&
                 (not is_nil(claim.owner_run_id) or not is_nil(claim.active_switch_id) or
                    not is_nil(claim.fenced_until_stop_of_run_id)) do
              Repo.rollback(:worktree_claimed)
            end
          end)

          Repo.update_all(
            from(t in "worktree_relay_transfers", where: t.id == type(^transfer.id, :binary_id)),
            set: [
              state: "reserved",
              verified_target_worktree_id: Ecto.UUID.dump!(target_worktree_id),
              updated_at: now
            ]
          )

          %{
            "replayed" => false,
            "transfer_id" => transfer.id,
            "state" => "reserved",
            "target_worktree_id" => target_worktree_id
          }
      end
    end)
  end

  def reserve_transfer(_transfer_id, _credential, _attrs), do: {:error, :unauthorized_credential_class}

  @doc """
  Serialized commit-or-cancel reconciliation for an ambiguous relay transfer completion
  or crash recovery (R3 New P1).

  Acquires `FOR UPDATE` on the transfer row (in canonical task -> room -> transfer order)
  and atomically decides EITHER:
    - transfer is already `transferred` (returns `state: "transferred"` — destination MUST keep
      the promoted checkout and NOT roll back!), OR
    - transfer was `reserved`/`consented`/`staged`/`expired` and is now atomically transitioned
      to `aborted` (returns `state: "aborted"` — destination may now safely roll back AND
      the reservation fence is cleanly released!).
  """
  @spec reconcile_transfer(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def reconcile_transfer(transfer_id, credential, attrs \\ %{})

  def reconcile_transfer(
        transfer_id,
        %Credential{kind: :instance_token, instance_id: target_instance_id} = credential,
        attrs
      ) do
    rollback_completed? = Support.attr(attrs, :rollback_completed) == true

    Repo.transaction(fn ->
      transfer_peek = fetch_transfer!(transfer_id)
      {task, _room} = Support.lock_task_and_room_by_task!(transfer_peek.task_id)
      Driver.authorize_task_member!(task, credential)
      transfer = lock_transfer!(transfer_id)
      now = Support.now()

      cond do
        transfer.target_instance_id != target_instance_id ->
          Repo.rollback(:unauthorized)

        transfer.state == "transferred" ->
          %{
            "transfer_id" => transfer.id,
            "state" => "transferred",
            "verified_target_worktree_id" => transfer.verified_target_worktree_id,
            "candidate_oid" => transfer.candidate_oid
          }

        transfer.state == "aborted" ->
          %{
            "transfer_id" => transfer.id,
            "state" => "aborted",
            "verified_target_worktree_id" => transfer.verified_target_worktree_id,
            "candidate_oid" => transfer.candidate_oid
          }

        transfer.state in ["reserved", "rolling_back"] and not rollback_completed? ->
          if transfer.state != "rolling_back" do
            Repo.update_all(
              from(t in "worktree_relay_transfers", where: t.id == type(^transfer.id, :binary_id)),
              set: [state: "rolling_back", updated_at: now]
            )
          end

          %{
            "transfer_id" => transfer.id,
            "state" => "rolling_back",
            "verified_target_worktree_id" => transfer.verified_target_worktree_id,
            "candidate_oid" => transfer.candidate_oid
          }

        # R3 New P1: Forbid jumping directly from `reserved` -> `aborted` even with
        # `rollback_completed: true`! Callers MUST transition `reserved -> rolling_back`
        # first under the destination OS lock before finalizing `rolling_back -> aborted`.
        transfer.state == "reserved" and rollback_completed? ->
          Repo.rollback(:relay_invalid_state)

        transfer.state in ["rolling_back", "consented", "staged", "expired"] ->
          Repo.update_all(
            from(t in "worktree_relay_transfers", where: t.id == type(^transfer.id, :binary_id)),
            set: [state: "aborted", updated_at: now]
          )

          %{
            "transfer_id" => transfer.id,
            "state" => "aborted",
            "verified_target_worktree_id" => transfer.verified_target_worktree_id,
            "candidate_oid" => transfer.candidate_oid
          }

        true ->
          Repo.rollback(:relay_invalid_state)
      end
    end)
  end

  def reconcile_transfer(_transfer_id, _credential, _attrs), do: {:error, :unauthorized_credential_class}

  @spec complete_transfer(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def complete_transfer(
        transfer_id,
        %Credential{kind: :instance_token, instance_id: target_instance_id} = credential,
        attrs
      ) do
    verified_oid = Support.attr(attrs, :verified_candidate_oid)
    target_worktree_id = Support.attr(attrs, :target_worktree_id)
    verified_manifest_sha = Support.attr(attrs, :verified_manifest_sha256)

    result =
      Repo.transaction(fn ->
        transfer_peek = fetch_transfer!(transfer_id)
        # Canonical lock ordering: task -> room -> transfer -> sorted worktrees -> sorted claims (R2 P1 & DB-order P2).
        {task, room} = Support.lock_task_and_room_by_task!(transfer_peek.task_id)
        Driver.authorize_task_member!(task, credential)
        transfer = lock_transfer!(transfer_id)
        now = Support.now()

        cond do
          transfer.target_instance_id != target_instance_id ->
            Repo.rollback(:unauthorized)

          # R2 Control snapshot P1: Require exact verified_manifest_sha256 on BOTH first
          # completion acceptance AND transferred replay!
          not valid_sha256?(verified_manifest_sha) ->
            Repo.rollback(:invalid_manifest_digest)

          transfer.state == "transferred" and verified_oid == transfer.candidate_oid and
            verified_manifest_sha == transfer.file_manifest_sha256 and
              transfer.verified_target_worktree_id == target_worktree_id ->
            %{
              replayed: true,
              transfer_id: transfer.id,
              state: "transferred",
              candidate_oid: transfer.candidate_oid,
              event: nil
            }

          transfer.state == "transferred" ->
            Repo.rollback(:idempotency_conflict)

          # R3 New P1: Forbid direct completion from `consented` without prior durable `reserved` fence!
          transfer.state != "reserved" ->
            Repo.rollback(:relay_consent_required)

          is_nil(transfer.verified_target_worktree_id) or
              transfer.verified_target_worktree_id != target_worktree_id ->
            Repo.rollback(:worktree_not_found)

          DateTime.after?(now, transfer.expires_at) ->
            Repo.rollback(:relay_consent_expired)

          verified_oid != transfer.candidate_oid ->
            Repo.rollback(:relay_candidate_mismatch)

          verified_manifest_sha != transfer.file_manifest_sha256 ->
            Repo.rollback(:relay_candidate_mismatch)

          # New P1: Revalidate current task source binding before rebinding!
          task.host_instance_id != transfer.source_instance_id or task.worktree_id != transfer.source_worktree_id ->
            Repo.rollback(:host_instance_mismatch)

          # New P1: Verify destination instance actually owns destination worktree UUID!
          not match?({:ok, _}, Support.cast_uuid(target_worktree_id)) ->
            Repo.rollback(:worktree_not_found)

          not destination_worktree_owned?(target_instance_id, target_worktree_id) ->
            Repo.rollback(:worktree_not_found)

          true ->
            # R2 Control snapshot P1 + R2 DB-order P2:
            # Lock BOTH existing parent `worktrees` rows in deterministic sorted UUID order
            # (min(src_id, dst_id), max(src_id, dst_id)) BEFORE checking/locking `worktree_claims`.
            # Because `Worktrees.claim/2`, `Claims.acquire/3`, and `Admission.admit_next/3` also
            # lock the parent `worktrees` row before reading/inserting a claim:
            #   1) An absent claim row is fenced against concurrent first-writer insertion; and
            #   2) Opposite-direction transfers (A -> B and B -> A) lock in the exact same order
            #      and never deadlock!
            # Note: lock worktrees BEFORE checking claims; re-verify task binding matches source!
            pairs =
              [
                {transfer.source_instance_id, transfer.source_worktree_id},
                {target_instance_id, target_worktree_id}
              ]
              |> Enum.uniq_by(fn {_inst, wt_id} -> wt_id end)
              |> Enum.sort_by(fn {_inst, wt_id} -> wt_id end)

            lock_worktrees_sorted!(pairs)

            Enum.each(pairs, fn {inst_id, wt_id} ->
              claim = lock_claim(inst_id, wt_id)

              if claim &&
                   (not is_nil(claim.owner_run_id) or not is_nil(claim.active_switch_id) or
                      not is_nil(claim.fenced_until_stop_of_run_id)) do
                Repo.rollback(:worktree_claimed)
              end
            end)

            # Rebind task host_instance_id + worktree_id only after both sides & consent are verified.

            Repo.update_all(
              from(t in "tasks", where: t.id == type(^task.id, :binary_id)),
              set: [
                host_instance_id: Ecto.UUID.dump!(target_instance_id),
                worktree_id: Ecto.UUID.dump!(target_worktree_id),
                updated_at: now
              ]
            )

            Repo.update_all(
              from(t in "worktree_relay_transfers", where: t.id == type(^transfer.id, :binary_id)),
              set: [
                state: "transferred",
                verified_target_worktree_id: Ecto.UUID.dump!(target_worktree_id),
                completed_at: now,
                updated_at: now
              ]
            )

            event =
              EventLog.append!(room, %{
                kind: "relay_state",
                author_kind: "system",
                payload: %{
                  "relay_kind" => "snapshot_transfer",
                  "state" => "transferred",
                  "transfer_id" => transfer.id,
                  "candidate_oid" => transfer.candidate_oid,
                  "source_instance_id" => transfer.source_instance_id,
                  "target_instance_id" => target_instance_id,
                  "target_worktree_id" => target_worktree_id
                }
              })

            %{
              replayed: false,
              transfer_id: transfer.id,
              state: "transferred",
              candidate_oid: transfer.candidate_oid,
              event: event
            }
        end
      end)

    with {:ok, receipt} <- result do
      if receipt.event, do: EventLog.broadcast(receipt.event)
      {:ok, receipt}
    end
  end

  def complete_transfer(_transfer_id, _credential, _attrs), do: {:error, :unauthorized_credential_class}

  defp fetch_transfer!(transfer_id) do
    uuid = Support.uuid!(transfer_id)

    case Repo.one(
           from(t in "worktree_relay_transfers",
             where: t.id == type(^uuid, :binary_id),
             select: %{id: t.id, task_id: t.task_id, workroom_id: t.workroom_id}
           )
         ) do
      nil ->
        Repo.rollback(:relay_not_found)

      row ->
        %{
          id: Support.uuid_string(row.id),
          task_id: Support.uuid_string(row.task_id),
          workroom_id: Support.uuid_string(row.workroom_id)
        }
    end
  end

  defp destination_worktree_owned?(instance_id, worktree_id) do
    Repo.exists?(
      from(w in "worktrees",
        where:
          w.id == type(^Support.uuid!(worktree_id), :binary_id) and
            w.instance_id == type(^Support.uuid!(instance_id), :binary_id)
      )
    )
  end

  defp lock_worktrees_sorted!(pairs) do
    pairs
    |> Enum.uniq_by(fn {_inst, wt_id} -> wt_id end)
    |> Enum.sort_by(fn {_inst, wt_id} -> wt_id end)
    |> Enum.each(fn {inst_id, wt_id} ->
      case Repo.one(
             from(w in "worktrees",
               where:
                 w.id == type(^Support.uuid!(wt_id), :binary_id) and
                   w.instance_id == type(^Support.uuid!(inst_id), :binary_id),
               select: w.id,
               lock: "FOR UPDATE"
             )
           ) do
        nil -> Repo.rollback(:worktree_not_found)
        _id -> :ok
      end
    end)
  end

  defp authorize_transfer_reader?(row, %Credential{kind: :instance_token, instance_id: instance_id}) do
    instance_id == Support.uuid_string(row.source_instance_id) or
      instance_id == Support.uuid_string(row.target_instance_id)
  end

  defp authorize_transfer_reader?(row, %Credential{kind: :user_session, user_id: user_id}) do
    case Repo.one(from(t in "tasks", where: t.id == ^row.task_id, select: t.project_id)) do
      nil -> false
      project_id -> Support.project_member?(Support.uuid_string(project_id), user_id)
    end
  end

  defp lock_claim(instance_id, worktree_id) do
    Repo.one(
      from(c in "worktree_claims",
        where:
          c.instance_id == type(^Support.uuid!(instance_id), :binary_id) and
            c.worktree_id == type(^Support.uuid!(worktree_id), :binary_id),
        select: %{
          owner_run_id: c.owner_run_id,
          owner_fence: c.owner_fence,
          active_switch_id: c.active_switch_id,
          fenced_until_stop_of_run_id: c.fenced_until_stop_of_run_id
        },
        lock: "FOR UPDATE"
      )
    )
  end

  defp lock_transfer!(transfer_id) do
    uuid = Support.uuid!(transfer_id)

    case Repo.one(
           from(t in "worktree_relay_transfers",
             where: t.id == type(^uuid, :binary_id),
             select: %{
               id: t.id,
               task_id: t.task_id,
               workroom_id: t.workroom_id,
               source_instance_id: t.source_instance_id,
               source_worktree_id: t.source_worktree_id,
               target_instance_id: t.target_instance_id,
               candidate_oid: t.candidate_oid,
               file_manifest_sha256: t.file_manifest_sha256,
               state: t.state,
               verified_target_worktree_id: t.verified_target_worktree_id,
               expires_at: t.expires_at
             },
             lock: "FOR UPDATE"
           )
         ) do
      nil ->
        Repo.rollback(:relay_not_found)

      row ->
        row
        |> Map.update!(:verified_target_worktree_id, &Support.uuid_string/1)
        |> Map.update!(:id, &Support.uuid_string/1)
        |> Map.update!(:task_id, &Support.uuid_string/1)
        |> Map.update!(:workroom_id, &Support.uuid_string/1)
        |> Map.update!(:source_instance_id, &Support.uuid_string/1)
        |> Map.update!(:source_worktree_id, &Support.uuid_string/1)
        |> Map.update!(:target_instance_id, &Support.uuid_string/1)
    end
  end

  defp valid_oid?(value) when is_binary(value), do: Regex.match?(~r/^[0-9a-f]{40}([0-9a-f]{24})?$/, value)
  defp valid_oid?(_), do: false

  defp valid_sha256?(value) when is_binary(value), do: Regex.match?(~r/^[0-9a-f]{64}$/, value)
  defp valid_sha256?(_), do: false

  defp normalize_ttl(value) when is_integer(value) and value in 10..600, do: value
  defp normalize_ttl(_), do: @default_ttl_seconds
end
