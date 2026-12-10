defmodule SymmetryControl.Workrooms.Threads do
  @moduledoc """
  Workroom thread creation, subscriptions, durable follower inbox delivery, and
  thread summaries, plus task artifact pinning (P2-09).
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.EventLog
  alias SymmetryControl.Workrooms.Support

  @max_body_bytes 65_536

  @spec open_thread(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def open_thread(workroom_id, credential, attrs) do
    if credential.kind == :user_session do
      root_seq = Support.attr(attrs, :root_event_seq)

      if not is_integer(root_seq) or root_seq < 1 do
        {:error, :invalid_thread}
      else
        Repo.transaction(fn ->
          {_task, room} = Support.lock_task_and_room!(workroom_id)
          Support.authorize_room_member!(room, credential)

          if root_seq > room.room_seq do
            Repo.rollback(:event_not_found)
          end

          id = Ecto.UUID.generate()

          Repo.insert_all(
            "threads",
            [
              %{
                id: Ecto.UUID.dump!(id),
                workroom_id: Ecto.UUID.dump!(room.id),
                root_event_seq: root_seq,
                title: Support.attr(attrs, :title)
              }
            ],
            on_conflict: :nothing
          )

          thread_id =
            Repo.one(
              from(t in "threads",
                where: t.workroom_id == type(^room.id, :binary_id) and t.root_event_seq == ^root_seq,
                select: t.id
              )
            )

          case Ecto.UUID.cast(thread_id) do
            {:ok, uuid} ->
              Repo.insert_all(
                "thread_subscriptions",
                [%{thread_id: Ecto.UUID.dump!(uuid), user_id: Ecto.UUID.dump!(credential.user_id)}],
                on_conflict: :nothing
              )

              %{"thread_id" => uuid, "workroom_id" => room.id, "root_event_seq" => root_seq}

            :error ->
              Repo.rollback(:invalid_thread)
          end
        end)
      end
    else
      {:error, :unauthorized_credential_class}
    end
  end

  @spec subscribe_thread(String.t(), String.t(), Credential.t()) :: {:ok, map()} | {:error, term()}
  def subscribe_thread(workroom_id, thread_id, credential) do
    if credential.kind == :user_session do
      Repo.transaction(fn ->
        {_task, room} = Support.lock_task_and_room!(workroom_id)
        Support.authorize_room_member!(room, credential)
        verified_thread_id = validate_thread!(room, thread_id)

        Repo.insert_all(
          "thread_subscriptions",
          [%{thread_id: Ecto.UUID.dump!(verified_thread_id), user_id: Ecto.UUID.dump!(credential.user_id)}],
          on_conflict: :nothing
        )

        %{"thread_id" => verified_thread_id, "user_id" => credential.user_id, "subscribed" => true}
      end)
    else
      {:error, :unauthorized_credential_class}
    end
  end

  @spec summarize_thread(String.t(), String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def summarize_thread(workroom_id, thread_id, credential, attrs) do
    if credential.kind == :user_session do
      summary = Support.attr(attrs, :summary) || Support.attr(attrs, :body)

      if is_binary(summary) and byte_size(summary) > 0 and byte_size(summary) <= @max_body_bytes do
        result =
          Repo.transaction(fn ->
            {_task, room} = Support.lock_task_and_room!(workroom_id)
            Support.authorize_room_member!(room, credential)
            verified_thread_id = validate_thread!(room, thread_id)

            event =
              EventLog.append!(room, %{
                kind: "thread_summary",
                author_kind: "user",
                author_user_id: credential.user_id,
                payload: %{
                  "thread_id" => verified_thread_id,
                  "body" => summary
                }
              })

            %{event: event, seq: event["seq"], thread_id: verified_thread_id}
          end)

        with {:ok, receipt} <- result do
          EventLog.broadcast(receipt.event)
          {:ok, receipt}
        end
      else
        {:error, :invalid_body}
      end
    else
      {:error, :unauthorized_credential_class}
    end
  end

  @spec list_inbox(Credential.t(), keyword()) :: {:ok, [map()]} | {:error, term()}
  def list_inbox(credential, opts \\ [])

  def list_inbox(%Credential{kind: :user_session, user_id: user_id}, opts) do
    limit = min(max(Keyword.get(opts, :limit, 50), 1), 200)

    items =
      from(i in "user_inbox_items",
        where: i.user_id == type(^Support.uuid!(user_id), :binary_id),
        order_by: [desc: i.inserted_at],
        limit: ^limit,
        select: %{
          id: i.id,
          workroom_id: i.workroom_id,
          thread_id: i.thread_id,
          event_seq: i.event_seq,
          kind: i.kind,
          read_at: i.read_at,
          inserted_at: i.inserted_at
        }
      )
      |> Repo.all()
      |> Enum.map(fn row ->
        %{
          "id" => Support.uuid_string(row.id),
          "workroom_id" => Support.uuid_string(row.workroom_id),
          "thread_id" => Support.uuid_string(row.thread_id),
          "event_seq" => row.event_seq,
          "kind" => row.kind,
          "read_at" => row.read_at && DateTime.to_iso8601(row.read_at),
          "inserted_at" => DateTime.to_iso8601(row.inserted_at)
        }
      end)

    {:ok, items}
  end

  def list_inbox(_credential, _opts), do: {:error, :unauthorized_credential_class}

  @valid_plan_states ~w(pending in_progress done blocked)

  @doc """
  Toggles or updates a durable `task_plan_items` row in a transaction and
  appends a sequenced `plan_updated` room event carrying the authoritative
  effective plan array.
  """
  @spec update_plan_item(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def update_plan_item(workroom_id, %Credential{kind: :user_session} = credential, attrs) do
    item_key = Support.attr(attrs, :item_key)
    next_state = Support.attr(attrs, :state)
    client_cmd_id = Support.attr(attrs, :client_command_id)

    cond do
      not is_binary(item_key) or byte_size(item_key) not in 1..256 ->
        {:error, :invalid_plan_item}

      next_state not in @valid_plan_states ->
        {:error, :invalid_plan_state}

      true ->
        req_digest =
          SymmetryControl.CanonicalJson.sha256(%{
            "workroom_id" => workroom_id,
            "item_key" => item_key,
            "state" => next_state
          })

        result =
          Repo.transaction(fn ->
            {task, room} = Support.lock_task_and_room!(workroom_id)
            Support.authorize_room_member!(room, credential)
            if is_nil(task), do: Repo.rollback(:task_required)

            case Support.lookup_mutation_receipt(
                   room.id,
                   credential.user_id,
                   "update_plan_item",
                   client_cmd_id,
                   req_digest
                 ) do
              :conflict ->
                Repo.rollback(:idempotency_conflict)

              {:replay, stored} ->
                %{
                  replayed: true,
                  event: nil,
                  event_seq: stored["event_seq"],
                  plan: stored["plan"]
                }

              :none ->
                case Repo.update_all(
                       from(p in "task_plan_items",
                         where: p.task_id == type(^task.id, :binary_id) and p.item_key == ^item_key
                       ),
                       set: [state: next_state, updated_at: Support.now()]
                     ) do
                  {1, _} ->
                    items =
                      from(p in "task_plan_items",
                        where: p.task_id == type(^task.id, :binary_id),
                        order_by: [asc: p.ordinal, asc: p.inserted_at],
                        limit: 200,
                        select: %{item_key: p.item_key, title: p.title, state: p.state, ordinal: p.ordinal}
                      )
                      |> Repo.all()
                      |> Enum.map(fn item ->
                        %{
                          "item_key" => item.item_key,
                          "title" => item.title,
                          "state" => item.state,
                          "ordinal" => item.ordinal
                        }
                      end)

                    event =
                      EventLog.append!(room, %{
                        kind: "plan_updated",
                        author_kind: "user",
                        author_user_id: credential.user_id,
                        payload: %{"items" => items, "updated_item_key" => item_key, "state" => next_state}
                      })

                    Support.store_mutation_receipt!(
                      room.id,
                      credential.user_id,
                      "update_plan_item",
                      client_cmd_id,
                      req_digest,
                      %{"event_seq" => event["seq"], "plan" => items}
                    )

                    %{replayed: false, event: event, event_seq: event["seq"], plan: items}

                  _ ->
                    Repo.rollback(:plan_item_not_found)
                end
            end
          end)

        with {:ok, receipt} <- result do
          if receipt.event, do: EventLog.broadcast(receipt.event)
          {:ok, receipt}
        end
    end
  end

  def update_plan_item(_workroom_id, _credential, _attrs), do: {:error, :unauthorized_credential_class}

  @doc """
  Production write owner for `task_pinned_artifacts` (P2-09).
  Only an authorized task member (human user session) or owning instance may pin an artifact.
  """
  @spec pin_artifact(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def pin_artifact(task_id, credential, attrs) do
    key = Support.attr(attrs, :artifact_key)
    title = Support.attr(attrs, :title)
    kind = Support.attr(attrs, :kind, "note")
    uri = Support.attr(attrs, :uri)
    sha256 = Support.attr(attrs, :sha256)
    metadata = Support.attr(attrs, :metadata, %{})

    cond do
      credential.kind not in [:user_session, :instance_token] ->
        {:error, :unauthorized_credential_class}

      not is_binary(key) or byte_size(key) not in 1..256 ->
        {:error, :invalid_artifact}

      not is_binary(title) or byte_size(title) not in 1..512 ->
        {:error, :invalid_artifact}

      not is_binary(kind) or byte_size(kind) not in 1..64 ->
        {:error, :invalid_artifact}

      not is_map(metadata) ->
        {:error, :invalid_artifact}

      true ->
        Repo.transaction(fn ->
          {task, room} = Support.lock_task_and_room_by_task!(task_id)
          Support.authorize_room_member!(room, credential)

          Repo.insert_all(
            "task_pinned_artifacts",
            [
              %{
                task_id: Ecto.UUID.dump!(task.id),
                artifact_key: key,
                title: title,
                kind: kind,
                uri: uri,
                sha256: sha256,
                metadata: metadata
              }
            ],
            on_conflict: {:replace, [:title, :kind, :uri, :sha256, :metadata]},
            conflict_target: [:task_id, :artifact_key]
          )

          %{
            "task_id" => task.id,
            "artifact_key" => key,
            "title" => title,
            "kind" => kind,
            "uri" => uri,
            "sha256" => sha256
          }
        end)
    end
  end

  @spec validate_thread!(map(), String.t() | nil) :: String.t() | nil
  def validate_thread!(_room, nil), do: nil
  def validate_thread!(_room, ""), do: nil

  def validate_thread!(room, thread_id) do
    case Support.cast_uuid(thread_id) do
      {:ok, uuid} ->
        if Repo.one(
             from(t in "threads",
               where: t.id == type(^uuid, :binary_id) and t.workroom_id == type(^room.id, :binary_id),
               select: t.id
             )
           ) do
          thread_id
        else
          Repo.rollback(:thread_not_found)
        end

      :error ->
        Repo.rollback(:thread_not_found)
    end
  end

  @spec notify_followers!(String.t(), String.t(), integer(), String.t() | nil) :: [String.t()]
  def notify_followers!(workroom_id, thread_id, event_seq, author_user_id) do
    now = Support.now()

    query =
      from(s in "thread_subscriptions",
        where: s.thread_id == type(^thread_id, :binary_id),
        select: s.user_id
      )

    query =
      if is_binary(author_user_id) do
        where(query, [s], s.user_id != type(^author_user_id, :binary_id))
      else
        query
      end

    followers = query |> Repo.all() |> Enum.map(&Support.uuid_string/1)

    if followers != [] do
      Repo.update_all(
        from(s in "thread_subscriptions",
          where:
            s.thread_id == type(^thread_id, :binary_id) and
              s.user_id in ^Enum.map(followers, &Ecto.UUID.dump!/1)
        ),
        set: [notified_at: now]
      )

      inbox_rows =
        Enum.map(followers, fn follower_id ->
          %{
            user_id: Ecto.UUID.dump!(follower_id),
            workroom_id: Ecto.UUID.dump!(workroom_id),
            thread_id: Ecto.UUID.dump!(thread_id),
            event_seq: event_seq,
            kind: "thread_reply",
            inserted_at: now
          }
        end)

      Repo.insert_all("user_inbox_items", inbox_rows, on_conflict: :nothing)
    end

    followers
  end
end
