defmodule SymmetryControl.Workrooms.Redaction do
  @moduledoc """
  Quarantine tombstones with an advance-only redaction epoch.

  Redacting an event marks the durable row quarantined, increments
  `workrooms.redaction_version`, and appends a sequenced `redaction_applied` event so
  reconnecting clients can verify the new epoch through contiguous replay. The mutation
  is one idempotent room command: `client_command_id` plus the canonical request digest
  replay the exact stored response.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.Command
  alias SymmetryControl.Workrooms.EventLog
  alias SymmetryControl.Workrooms.RoomAccess
  alias SymmetryControl.Workrooms.StateVersion

  @spec redact(String.t(), Credential.t(), integer(), String.t() | nil, String.t() | nil) ::
          {:ok, map()} | {:error, term()}
  def redact(workroom_id, credential, seq, reason \\ nil, client_command_id \\ nil)

  def redact(workroom_id, %Credential{kind: :user_session} = credential, seq, reason, client_command_id) do
    if not is_integer(seq) or seq < 1 do
      {:error, :invalid_seq}
    else
      attrs = %{
        client_command_id: client_command_id,
        digest: %{"workroom_id" => workroom_id, "seq" => seq, "reason" => reason}
      }

      {:workroom, workroom_id}
      |> Command.run(
        credential,
        "redact_event",
        attrs,
        fn ctx ->
          RoomAccess.authorize_room_member!(ctx.room, credential)
          RoomAccess.authorize_driver!(ctx.task, credential)
        end,
        fn ctx -> apply_redaction(ctx.room, credential, seq, reason) end
      )
      |> case do
        {:ok, receipt} -> {:ok, receipt(receipt)}
        {:error, reason} -> {:error, reason}
      end
    end
  end

  def redact(_workroom_id, _credential, _seq, _reason, _client_command_id), do: {:error, :unauthorized_credential_class}

  defp apply_redaction(room, credential, seq, reason) do
    event = EventLog.redact!(room, seq, credential.user_id, reason)
    redaction_version = event["payload"]["redaction_version"]
    scrub_admission_seeds!(room.id, seq)
    StateVersion.bump!(room.id)

    {%{"redaction_version" => redaction_version, "event" => event},
     [
       {:event, event},
       {:preview_invalidate, room.id, %{}},
       {:room_state, room.id}
     ]}
  end

  # A Run keeps the seed it was admitted with so an admit replay can return it. A seed cut
  # at or after the redacted event may embed it. Such a Run can no longer open a turn on
  # that seed (`stale_redaction_version`), so the copy is dropped rather than rewritten.
  defp scrub_admission_seeds!(room_id, seq) do
    Repo.update_all(
      from(r in "runs",
        join: e in "execution_requests",
        on: e.id == r.execution_request_id,
        where: e.workroom_id == type(^room_id, :binary_id) and r.seed_room_seq >= ^seq
      ),
      set: [admission_seed_payload: %{"redacted" => true}, admission_canonical_seed_json: nil]
    )
  end

  defp receipt(stored) do
    replayed = stored["replayed"] == true

    %{
      event: if(replayed, do: nil, else: stored["event"]),
      redaction_version: stored["redaction_version"],
      replayed: replayed
    }
  end
end
