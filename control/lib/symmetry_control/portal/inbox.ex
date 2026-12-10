defmodule SymmetryControl.Portal.Inbox do
  @moduledoc """
  Team-scoped Portal Inbox projection covering pending approvals (with driver
  actionability and turn identity), `steer_unknown`, `waiting_for_human_runner`,
  `held_for_human`, relevant non-expired staged relays, Dreaming conflicts, and
  targeted thread/human-relay-invite notifications.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Archive.MemoryNote
  alias SymmetryControl.Archive.Scope
  alias SymmetryControl.Portal
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms

  @spec list_inbox(Credential.t()) :: {:ok, map()} | {:error, :forbidden}
  def list_inbox(%Credential{kind: :user_session, user_id: user_id} = credential) do
    with {:ok, team_id} <- Scope.team_id(credential) do
      team_bin = Ecto.UUID.dump!(team_id)
      user_bin = Ecto.UUID.dump!(user_id)
      project_ids = Scope.project_ids(team_id)

      thread_items =
        case Workrooms.list_inbox(credential, limit: 50) do
          {:ok, rows} -> rows
          _ -> []
        end

      approvals = pending_approvals(team_bin, user_id)
      attention = attention_execution_items(team_bin)
      relays = pending_relays(team_bin, user_bin)
      conflicts = pending_dream_conflicts(project_ids)
      formatted_threads = Enum.map(thread_items, &format_thread_inbox/1)
      invite_count = Enum.count(formatted_threads, &(&1["kind"] == "human_relay_invite"))
      thread_count = length(formatted_threads) - invite_count

      {:ok,
       %{
         "items" =>
           Enum.sort_by(
             approvals ++ attention ++ relays ++ conflicts ++ formatted_threads,
             & &1["occurred_at"],
             :desc
           ),
         "counts" => %{
           "total" =>
             length(approvals) + length(attention) + length(relays) + length(conflicts) + length(formatted_threads),
           "approvals" => length(approvals),
           "attention" => length(attention),
           "relays" => length(relays) + invite_count,
           "conflicts" => length(conflicts),
           "threads" => thread_count
         },
         "user_id" => user_id
       }}
    end
  end

  def list_inbox(_credential), do: {:error, :forbidden}

  defp pending_approvals(team_bin, current_user_id) do
    from(a in "approval_requests",
      join: w in "workrooms",
      on: w.id == a.workroom_id,
      join: p in "projects",
      on: p.id == w.project_id,
      left_join: t in "tasks",
      on: t.id == w.task_id,
      where: p.team_id == ^team_bin and a.status == "pending",
      order_by: [desc: a.requested_at],
      limit: 50,
      select: %{
        id: a.id,
        workroom_id: a.workroom_id,
        run_id: a.run_id,
        turn_id: a.turn_id,
        driver_user_id: t.driver_user_id,
        title: t.title,
        payload: a.payload,
        requested_at: a.requested_at
      }
    )
    |> Repo.all()
    |> Enum.map(fn row ->
      payload = row.payload || %{}
      tool_name = payload["tool_name"] || payload["tool"] || "tool"
      approval_id = Portal.uuid_str(row.id)
      room_id = Portal.uuid_str(row.workroom_id)
      driver_id = Portal.uuid_str(row.driver_user_id)

      %{
        "id" => "approval:#{approval_id}",
        "kind" => "pending_approval",
        "title" => "Approval needed · #{tool_name}",
        "detail" => row.title || "Workroom tool prompt awaiting driver decision",
        "href" => "/portal/workrooms/#{room_id}",
        "workroom_id" => room_id,
        "approval_id" => approval_id,
        "run_id" => Portal.uuid_str(row.run_id),
        "turn_id" => row.turn_id,
        "can_act" => driver_id == current_user_id,
        "severity" => "attention",
        "occurred_at" => Portal.iso(row.requested_at)
      }
    end)
  end

  defp attention_execution_items(team_bin) do
    steer_unknown =
      from(e in "execution_requests",
        join: w in "workrooms",
        on: w.id == e.workroom_id,
        join: p in "projects",
        on: p.id == w.project_id,
        left_join: t in "tasks",
        on: t.id == w.task_id,
        where: p.team_id == ^team_bin and e.disposition == "steer_unknown" and e.state in ["pending", "running"],
        order_by: [desc: e.updated_at],
        limit: 50,
        select: %{
          id: e.id,
          workroom_id: e.workroom_id,
          disposition: e.disposition,
          target_agent_profile: e.target_agent_profile,
          title: t.title,
          updated_at: e.updated_at
        }
      )
      |> Repo.all()
      |> Enum.map(fn row ->
        room_id = Portal.uuid_str(row.workroom_id)

        %{
          "id" => "exec:#{Portal.uuid_str(row.id)}",
          "kind" => row.disposition,
          "title" => "#{row.disposition} · #{row.target_agent_profile || "agent"}",
          "detail" => row.title || "Execution requires operator review",
          "href" => "/portal/workrooms/#{room_id}",
          "workroom_id" => room_id,
          "severity" => "attention",
          "occurred_at" => Portal.iso(row.updated_at)
        }
      end)

    waiting_runner =
      from(e in "execution_requests",
        join: w in "workrooms",
        on: w.id == e.workroom_id,
        join: p in "projects",
        on: p.id == w.project_id,
        left_join: t in "tasks",
        on: t.id == w.task_id,
        left_join: r in "runs",
        on: r.execution_request_id == e.id and r.state in ["claimed", "running", "stopping"],
        where:
          p.team_id == ^team_bin and e.state == "pending" and e.disposition in ["wake", "stage"] and
            is_nil(r.id) and (is_nil(t.id) or t.execution_mode == "interactive"),
        order_by: [desc: e.updated_at],
        limit: 50,
        select: %{
          id: e.id,
          workroom_id: e.workroom_id,
          target_agent_profile: e.target_agent_profile,
          title: t.title,
          updated_at: e.updated_at
        }
      )
      |> Repo.all()
      |> Enum.map(fn row ->
        room_id = Portal.uuid_str(row.workroom_id)

        %{
          "id" => "runner:#{Portal.uuid_str(row.id)}",
          "kind" => "waiting_for_human_runner",
          "title" => "Waiting for human runner · #{row.target_agent_profile || "agent"}",
          "detail" => row.title || "Pending turn waiting for host member daemon to claim",
          "href" => "/portal/workrooms/#{room_id}",
          "workroom_id" => room_id,
          "severity" => "attention",
          "occurred_at" => Portal.iso(row.updated_at)
        }
      end)

    held_drafts =
      from(h in "held_drafts",
        join: w in "workrooms",
        on: w.id == h.workroom_id,
        join: p in "projects",
        on: p.id == w.project_id,
        left_join: t in "tasks",
        on: t.id == w.task_id,
        where: p.team_id == ^team_bin and h.state == "held_for_human",
        order_by: [desc: h.updated_at],
        limit: 50,
        select: %{id: h.id, workroom_id: h.workroom_id, event_seq: h.event_seq, title: t.title, updated_at: h.updated_at}
      )
      |> Repo.all()
      |> Enum.map(fn row ->
        room_id = Portal.uuid_str(row.workroom_id)

        %{
          "id" => "held:#{Portal.uuid_str(row.id)}",
          "kind" => "held_for_human",
          "title" => "held_for_human · seq ##{row.event_seq}",
          "detail" => row.title || "Draft held for human review after missed room events",
          "href" => "/portal/workrooms/#{room_id}",
          "workroom_id" => room_id,
          "severity" => "attention",
          "occurred_at" => Portal.iso(row.updated_at)
        }
      end)

    steer_unknown ++ waiting_runner ++ held_drafts
  end

  defp pending_relays(team_bin, user_bin) do
    now = DateTime.utc_now()

    from(r in "worktree_relay_transfers",
      join: t in "tasks",
      on: t.id == r.task_id,
      join: p in "projects",
      on: p.id == t.project_id,
      join: ti in "instances",
      on: ti.id == r.target_instance_id,
      where:
        p.team_id == ^team_bin and r.state in ["staged", "consented"] and r.expires_at > ^now and
          (ti.owner_user_id == ^user_bin or t.driver_user_id == ^user_bin),
      order_by: [desc: r.inserted_at],
      limit: 30,
      select: %{
        id: r.id,
        workroom_id: r.workroom_id,
        title: t.title,
        candidate_oid: r.candidate_oid,
        state: r.state,
        expires_at: r.expires_at,
        inserted_at: r.inserted_at
      }
    )
    |> Repo.all()
    |> Enum.map(fn row ->
      room_id = Portal.uuid_str(row.workroom_id)

      %{
        "id" => "relay:#{Portal.uuid_str(row.id)}",
        "kind" => "incoming_relay",
        "title" => "Relay #{row.state} · #{String.slice(row.candidate_oid || "", 0, 8)}",
        "detail" => row.title || "Worktree snapshot relay ready for consent",
        "href" => "/portal/workrooms/#{room_id}?tab=participants",
        "workroom_id" => room_id,
        "severity" => "info",
        "occurred_at" => Portal.iso(row.inserted_at)
      }
    end)
  end

  defp pending_dream_conflicts([]), do: []

  defp pending_dream_conflicts(project_ids) do
    from(n in MemoryNote,
      where: n.project_id in ^project_ids and n.state == "proposed_conflict",
      order_by: [desc: n.updated_at],
      limit: 30,
      select: %{id: n.id, slug: n.slug, category: n.category, updated_at: n.updated_at}
    )
    |> Repo.all()
    |> Enum.map(fn row ->
      %{
        "id" => "dream:#{row.id}",
        "kind" => "proposed_conflict",
        "title" => "Dreaming conflict · #{row.slug}",
        "detail" => "Proposed update conflicts with human-verified #{row.category} note",
        "href" => "/portal/sessions?view=memory&note=#{URI.encode_www_form(row.id)}",
        "workroom_id" => nil,
        "severity" => "attention",
        "occurred_at" => Portal.iso(row.updated_at)
      }
    end)
  end

  defp format_thread_inbox(row) do
    is_invite = row["kind"] == "human_relay_invite"

    %{
      "id" => "thread:#{row["id"]}",
      "kind" => row["kind"] || "thread_reply",
      "title" =>
        if(is_invite,
          do: "In-place relay invite · seq ##{row["event_seq"]}",
          else: "Thread activity · seq ##{row["event_seq"]}"
        ),
      "detail" =>
        if(is_invite,
          do: "Teammate invited you to inspect or take driver in-place",
          else: "Subscribed thread update"
        ),
      "href" =>
        if(is_invite,
          do: "/portal/workrooms/#{row["workroom_id"]}?tab=participants",
          else: "/portal/workrooms/#{row["workroom_id"]}"
        ),
      "workroom_id" => row["workroom_id"],
      "severity" => if(is_invite, do: "attention", else: "info"),
      "occurred_at" => row["inserted_at"]
    }
  end
end
