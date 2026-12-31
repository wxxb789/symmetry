defmodule SymmetryControl.Workrooms.RoomAccess do
  @moduledoc """
  Who may act on a Workroom.

  A room is project-scoped collaboration: a user session acts through project team
  membership, a run token acts only for its own run, and an instance token acts only when
  it hosts the task or owns a run in the room. Recall MCP tokens are scoped to read-only
  recall and are never Workroom credentials. Task mutations additionally require project
  membership and, where gated, the driver seat.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID

  @spec authorize_room_member!(map(), Credential.t()) :: :ok
  def authorize_room_member!(room, credential) do
    if room_credential_authorized?(room, credential), do: :ok, else: Repo.rollback(:unauthorized)
  end

  @spec room_credential_authorized?(map(), Credential.t()) :: boolean()
  def room_credential_authorized?(room, %Credential{kind: :user_session, user_id: user_id}) when is_binary(user_id) do
    room_member?(room, user_id)
  end

  def room_credential_authorized?(room, %Credential{kind: :instance_token, instance_id: instance_id, user_id: user_id})
      when is_binary(instance_id) and is_binary(user_id) do
    room_member?(room, user_id) and instance_active_for_room?(room, instance_id)
  end

  def room_credential_authorized?(room, %Credential{kind: :run_token, id: run_id, user_id: user_id})
      when is_binary(run_id) and is_binary(user_id) do
    room_member?(room, user_id) and run_belongs_to_room?(room.id, run_id)
  end

  def room_credential_authorized?(_room, _credential), do: false

  @spec authorize_task_member!(map(), Credential.t()) :: :ok
  def authorize_task_member!(task, %Credential{user_id: user_id}) when is_binary(user_id) do
    if project_member?(task.project_id, user_id), do: :ok, else: Repo.rollback(:unauthorized)
  end

  def authorize_task_member!(_task, _credential), do: Repo.rollback(:unauthorized)

  @doc "Requires the credential's user to hold the task driver seat (no seat means unrestricted)."
  @spec authorize_driver!(map() | nil, Credential.t()) :: :ok
  def authorize_driver!(nil, _credential), do: :ok

  def authorize_driver!(%{driver_user_id: driver_user_id}, %Credential{user_id: user_id}) do
    if driver_user_id == user_id, do: :ok, else: Repo.rollback(:driver_required)
  end

  @spec room_member?(map(), String.t()) :: boolean()
  def room_member?(%{project_id: project_id}, user_id) when is_binary(user_id) do
    project_member?(project_id, user_id)
  end

  def room_member?(_room, _user_id), do: false

  @spec project_member?(String.t(), String.t()) :: boolean()
  def project_member?(project_id, user_id) when is_binary(project_id) and is_binary(user_id) do
    Repo.exists?(
      from(p in "projects",
        join: u in "users",
        on: u.team_id == p.team_id,
        where: p.id == type(^project_id, :binary_id) and u.id == type(^UUID.cast!(user_id), :binary_id)
      )
    )
  end

  def project_member?(_project_id, _user_id), do: false

  defp instance_active_for_room?(room, instance_id) do
    # An instance token may join a room in its team when it is the task's host instance,
    # owns a run in the room, or belongs to the same team (for initial writer admission).
    if is_binary(room.task_id) do
      case Repo.one(from(t in "tasks", where: t.id == type(^room.task_id, :binary_id), select: t.host_instance_id)) do
        nil ->
          true

        host_id ->
          UUID.string(host_id) == instance_id or
            Repo.exists?(
              from(r in "runs",
                join: e in "execution_requests",
                on: e.id == r.execution_request_id,
                where:
                  e.workroom_id == type(^room.id, :binary_id) and
                    r.instance_id == type(^instance_id, :binary_id)
              )
            )
      end
    else
      true
    end
  end

  defp run_belongs_to_room?(room_id, run_id) do
    case UUID.cast(run_id) do
      {:ok, uuid} ->
        Repo.exists?(
          from(r in "runs",
            join: e in "execution_requests",
            on: e.id == r.execution_request_id,
            where: r.id == type(^uuid, :binary_id) and e.workroom_id == type(^room_id, :binary_id)
          )
        )

      :error ->
        false
    end
  end
end
