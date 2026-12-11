defmodule SymmetryControl.Workrooms.Redaction do
  @moduledoc """
  Quarantine tombstones with an advance-only redaction epoch.

  Redacting an event marks the durable row quarantined, increments
  `workrooms.redaction_version`, and appends a sequenced `redaction_applied` event so
  reconnecting clients can verify the new epoch through contiguous replay.
  """

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.EventLog
  alias SymmetryControl.Workrooms.Support

  @spec redact(String.t(), Credential.t(), integer(), String.t() | nil, String.t() | nil) ::
          {:ok, map()} | {:error, term()}
  def redact(workroom_id, credential, seq, reason \\ nil, client_command_id \\ nil)

  def redact(workroom_id, %Credential{kind: :user_session} = credential, seq, reason, client_command_id) do
    if not is_integer(seq) or seq < 1 do
      {:error, :invalid_seq}
    else
      req_digest =
        CanonicalJson.sha256(%{
          "workroom_id" => workroom_id,
          "seq" => seq,
          "reason" => reason
        })

      result =
        Repo.transaction(fn ->
          {task, room} = Support.lock_task_and_room!(workroom_id)

          Support.authorize_room_member!(room, credential)
          Support.authorize_driver!(task, credential)

          case Support.lookup_mutation_receipt(
                 room.id,
                 credential.user_id,
                 "redact_event",
                 client_command_id,
                 req_digest
               ) do
            :conflict ->
              Repo.rollback(:idempotency_conflict)

            {:replay, stored} ->
              %{
                event: nil,
                redaction_version: stored["redaction_version"],
                replayed: true
              }

            :none ->
              event = EventLog.redact!(room, seq, credential.user_id, reason)
              redaction_version = event["payload"]["redaction_version"]

              Support.store_mutation_receipt!(
                room.id,
                credential.user_id,
                "redact_event",
                client_command_id,
                req_digest,
                %{"redaction_version" => redaction_version, "event_seq" => event["seq"]}
              )

              %{event: event, redaction_version: redaction_version, replayed: false}
          end
        end)

      with {:ok, receipt} <- result do
        if receipt.event, do: EventLog.broadcast(receipt.event)
        {:ok, receipt}
      end
    end
  end

  def redact(_workroom_id, _credential, _seq, _reason, _client_command_id), do: {:error, :unauthorized_credential_class}
end
