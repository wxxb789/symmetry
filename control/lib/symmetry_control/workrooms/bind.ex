defmodule SymmetryControl.Workrooms.Bind do
  @moduledoc """
  Driver-consented initial Task-to-worktree binding.

  Only the current Task driver, using the matching `driver_revision`, can bind an
  unbound Task to a registered physical worktree on an active enrolled instance they
  own. The binding is initial-only: Snapshot Relay is the sole rebind path. Stale
  revisions, non-drivers, foreign instances, unregistered or mismatched checkouts, and
  a second Bind to another target leave the stored binding unchanged.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Clock
  alias SymmetryControl.Params
  alias SymmetryControl.Repo
  alias SymmetryControl.Tasks
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Command
  alias SymmetryControl.Workrooms.RoomAccess
  alias SymmetryControl.Workrooms.StateVersion

  @spec bind_task(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def bind_task(task_id, %Credential{kind: :user_session} = credential, attrs) when is_map(attrs) do
    expected_driver = Params.get(attrs, :expected_driver_revision)
    instance_id = Params.get(attrs, :instance_id)
    local_worktree_id = Params.get(attrs, :local_worktree_id)

    cmd_attrs = %{
      client_command_id: Params.get(attrs, :client_command_id),
      digest: %{
        "task_id" => task_id,
        "instance_id" => instance_id,
        "local_worktree_id" => local_worktree_id,
        "expected_driver_revision" => expected_driver
      }
    }

    Command.run(
      {:task, task_id},
      credential,
      "bind_worktree",
      cmd_attrs,
      fn ctx -> RoomAccess.authorize_task_member!(ctx.task, credential) end,
      fn ctx ->
        apply_bind(ctx.task, ctx.room, credential, expected_driver, instance_id, local_worktree_id)
      end
    )
  end

  def bind_task(_task_id, _credential, _attrs), do: {:error, :unauthorized_credential_class}

  defp apply_bind(task, room, credential, expected_driver, instance_id, local_worktree_id) do
    cond do
      task.driver_user_id != credential.user_id ->
        Repo.rollback(:driver_required)

      task.driver_revision != expected_driver ->
        Repo.rollback(:driver_revision_mismatch)

      true ->
        if Tasks.bound?(task) do
          instance = lock_owned_instance!(instance_id, credential.user_id)
          existing = bound_worktree(task)

          if (task.host_instance_id == UUID.string(instance.id) and existing) &&
               existing.local_worktree_id == local_worktree_id do
            receipt = receipt(task, instance, existing)
            {:replay_store, receipt, receipt, []}
          else
            Repo.rollback(:binding_exists)
          end
        else
          {instance, worktree} = lock_bind_target!(instance_id, local_worktree_id, credential.user_id)
          now = Clock.now()

          {updated, _rows} =
            Repo.update_all(
              from(t in "tasks",
                where: t.id == type(^task.id, :binary_id) and is_nil(t.host_instance_id) and is_nil(t.worktree_id)
              ),
              set: [
                host_instance_id: UUID.dump(instance.id),
                worktree_id: UUID.dump(worktree.id),
                updated_at: now
              ]
            )

          if updated != 1, do: Repo.rollback(:binding_exists)

          StateVersion.bump!(room.id)
          {:store, receipt(task, instance, worktree), receipt(task, instance, worktree), [{:room_state, room.id}]}
        end
    end
  end

  # Canonical order is task -> worktree -> instance (matching Admission and Occupancy):
  # heartbeat holds the instance FOR KEY SHARE while locking worktrees FOR UPDATE, so Bind
  # must never hold the instance lock while waiting for the worktree lock.
  defp lock_bind_target!(instance_id, local_worktree_id, user_id) do
    instance_uuid = UUID.cast!(instance_id)
    user_bin = UUID.dump(user_id)

    if Repo.one(
         from(i in "instances",
           where:
             i.id == type(^instance_uuid, :binary_id) and i.owner_user_id == ^user_bin and
               i.status == "active" and is_nil(i.revoked_at),
           select: i.id
         )
       ) == nil do
      Repo.rollback(:instance_not_found)
    end

    worktree =
      case Repo.one(
             from(w in "worktrees",
               where:
                 w.instance_id == type(^instance_uuid, :binary_id) and
                   w.local_worktree_id == ^local_worktree_id,
               select: %{id: w.id, local_worktree_id: w.local_worktree_id},
               lock: "FOR SHARE"
             )
           ) do
        nil -> Repo.rollback(:worktree_not_found)
        worktree -> worktree
      end

    instance =
      case Repo.one(
             from(i in "instances",
               where:
                 i.id == type(^instance_uuid, :binary_id) and i.owner_user_id == ^user_bin and
                   i.status == "active" and is_nil(i.revoked_at),
               select: %{id: i.id},
               lock: "FOR SHARE"
             )
           ) do
        nil -> Repo.rollback(:instance_not_found)
        instance -> instance
      end

    {instance, worktree}
  end

  defp lock_owned_instance!(instance_id, user_id) do
    instance_uuid = UUID.cast!(instance_id)
    user_bin = UUID.dump(user_id)

    case Repo.one(
           from(i in "instances",
             where:
               i.id == type(^instance_uuid, :binary_id) and i.owner_user_id == ^user_bin and
                 i.status == "active" and is_nil(i.revoked_at),
             select: %{id: i.id},
             lock: "FOR SHARE"
           )
         ) do
      nil -> Repo.rollback(:instance_not_found)
      instance -> instance
    end
  end

  defp bound_worktree(%{worktree_id: worktree_id}) when is_binary(worktree_id) do
    Repo.one(
      from(w in "worktrees",
        where: w.id == ^UUID.dump(worktree_id),
        select: %{id: w.id, local_worktree_id: w.local_worktree_id}
      )
    )
  end

  defp bound_worktree(_task), do: nil

  defp receipt(task, instance, worktree) do
    %{
      "task_id" => task.id,
      "host_instance_id" => UUID.string(instance.id),
      "worktree_id" => UUID.string(worktree.id),
      "local_worktree_id" => worktree.local_worktree_id,
      "driver_revision" => task.driver_revision
    }
  end
end
