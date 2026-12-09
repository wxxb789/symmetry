defmodule SymmetryControl.Workrooms.Redaction do
  @moduledoc """
  Quarantine tombstones with an advance-only redaction epoch.

  Redacting an event marks the durable row quarantined, increments
  `workrooms.redaction_version`, and appends a sequenced `redaction_applied` event so
  reconnecting clients can verify the new epoch through contiguous replay.
  """

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.EventLog
  alias SymmetryControl.Workrooms.Support

  @spec redact(String.t(), Credential.t(), integer(), String.t() | nil) :: {:ok, map()} | {:error, term()}
  def redact(workroom_id, credential, seq, reason \\ nil) do
    Support.authorize_human!(credential)

    if not is_integer(seq) or seq < 1 do
      {:error, :invalid_seq}
    else
      result =
        Repo.transaction(fn ->
          room = Support.fetch_room!(workroom_id)
          task = if room.task_id, do: Support.lock_task!(room.task_id)
          room = Support.lock_room!(room.id)

          Support.authorize_room_member!(room, credential)

          case task do
            nil ->
              :ok

            %{driver_user_id: driver_user_id} ->
              if driver_user_id != credential.user_id, do: Repo.rollback(:driver_required)
          end

          event = EventLog.redact!(room, seq, credential.user_id, reason)
          %{event: event, redaction_version: event["payload"]["redaction_version"]}
        end)

      with {:ok, receipt} <- result do
        EventLog.broadcast(receipt.event)
        {:ok, receipt}
      end
    end
  end
end
