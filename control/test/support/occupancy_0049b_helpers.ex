defmodule SymmetryControl.Occupancy0049bHelpers do
  @moduledoc false

  import Ecto.Query

  alias SymmetryControl.AuthFixtures
  alias SymmetryControl.ConnCase
  alias SymmetryControl.GraphFixtures
  alias SymmetryControl.Repo
  alias SymmetryControl.Tasks
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Messages

  @alice_path "/srv/symmetry-0049b/main"

  def world do
    unique = System.unique_integer([:positive])
    alice = AuthFixtures.user(%{"email" => "occupancy-#{unique}@example.com", "name" => "Occupancy Alice"})
    {_session, session_token} = AuthFixtures.session_token(alice)
    {instance, instance_token} = AuthFixtures.instance(alice, %{hostname: "occupancy-#{unique}"})
    project_id = GraphFixtures.project()
    local_worktree_id = sha256("worktree-" <> Integer.to_string(unique))

    put_worktree!(%{
      alice: alice,
      alice_token: session_token,
      alice_instance: instance,
      alice_instance_token: instance_token,
      alice_instance_id: instance.id,
      project_id: project_id,
      local_worktree_id: local_worktree_id
    })
  end

  def sha256(value), do: :sha256 |> :crypto.hash(value) |> Base.encode16(case: :lower)

  def uuid7 do
    unix_ms = System.os_time(:millisecond)
    <<_::48, rand_a::12, _::4, rest::64>> = :crypto.strong_rand_bytes(16)
    <<rand_b::62, _::2>> = <<rest::64>>
    format_uuid(<<unix_ms::48, 7::4, rand_a::12, 2::2, rand_b::62>>)
  end

  defp format_uuid(<<a::32, b::16, c::16, d::16, e::48>>) do
    [a, b, c, d, e]
    |> Enum.map(fn value -> value |> Integer.to_string(16) |> String.downcase() end)
    |> then(fn [p1, p2, p3, p4, p5] ->
      Enum.join(
        [
          String.pad_leading(p1, 8, "0"),
          String.pad_leading(p2, 4, "0"),
          String.pad_leading(p3, 4, "0"),
          String.pad_leading(p4, 4, "0"),
          String.pad_leading(p5, 12, "0")
        ],
        "-"
      )
    end)
  end

  def register_worktree!(instance, token, local_id, path \\ @alice_path) do
    body = %{
      "schema_version" => "symmetry.v2.worktree_registration",
      "instance_id" => instance.id,
      "worktree_id" => local_id,
      "git_dir_fs_id" => "gitdir-#{local_id}-#{System.unique_integer([:positive])}",
      "toplevel_fs_id" => "toplevel-#{local_id}-#{System.unique_integer([:positive])}",
      "git_common_dir_fs_id" => "common-#{local_id}",
      "toplevel" => path,
      "git_dir" => path <> "/.git",
      "display_path" => path
    }

    conn =
      ConnCase.build_conn()
      |> ConnCase.send_bearer(token)
      |> ConnCase.json_put("/api/v2/instances/#{instance.id}/worktrees/#{local_id}", body)

    if conn.status not in [200, 201], do: raise("register_worktree failed: #{conn.status} #{conn.resp_body}")
    ConnCase.json_body(conn)["worktree_id"]
  end

  defp put_worktree!(ctx) do
    worktree_id = register_worktree!(ctx.alice_instance, ctx.alice_instance_token, ctx.local_worktree_id)
    Map.put(ctx, :worktree_id, worktree_id)
  end

  def create_task!(ctx, attrs \\ %{}) do
    attrs =
      Map.merge(
        %{
          project_id: ctx.project_id,
          title: "0049b occupancy task",
          driver_user_id: ctx.alice.id,
          author_user_id: ctx.alice.id,
          default_agent_profile: "codex"
        },
        attrs
      )

    %{task: task, workroom: room} = Tasks.create!(:portal, attrs)
    %{task: task.id, room: room.id}
  end

  def bind_task!(ctx, task_id) do
    body = %{
      "instance_id" => ctx.alice_instance.id,
      "local_worktree_id" => ctx.local_worktree_id,
      "expected_driver_revision" => 1
    }

    resp =
      ConnCase.build_conn()
      |> ConnCase.send_bearer(ctx.alice_token)
      |> ConnCase.send_csrf(ctx.alice_token)
      |> ConnCase.json_post("/api/v2/tasks/#{task_id}/bind", body)

    if resp.status != 200, do: raise("bind_task failed: #{resp.status} #{resp.resp_body}")
    ConnCase.json_body(resp)
  end

  def wake!(ctx, room_id, client_msg_id \\ "occ-wake") do
    receipt =
      assert_ok!(
        Messages.post_message(room_id, GraphFixtures.user_credential(ctx.alice), %{
          body: "@codex implement the 0049b occupancy task",
          client_msg_id: client_msg_id
        }),
        "wake"
      )

    receipt.seq
  end

  def request_at!(room_id, seq) do
    from(e in "execution_requests",
      where: e.workroom_id == type(^room_id, :binary_id) and e.cause_event_seq == ^seq,
      select: %{
        id: e.id,
        state: e.state,
        access_mode: e.access_mode,
        disposition: e.disposition,
        current_generation: e.current_generation
      }
    )
    |> Repo.one!()
    |> Map.update!(:id, &UUID.string/1)
  end

  def admit_as(token, room_id, body) do
    ConnCase.build_conn() |> ConnCase.send_bearer(token) |> ConnCase.json_post("/api/v2/workrooms/#{room_id}/admit", body)
  end

  def post_as(token, path, body) do
    ConnCase.build_conn() |> ConnCase.send_bearer(token) |> ConnCase.json_post(path, body)
  end

  def put_as(token, path, body) do
    ConnCase.build_conn() |> ConnCase.send_bearer(token) |> ConnCase.json_put(path, body)
  end

  def put_session_as(token, path, body) do
    ConnCase.build_conn() |> ConnCase.send_bearer(token) |> ConnCase.send_csrf(token) |> ConnCase.json_put(path, body)
  end

  def post_session_as(token, path, body) do
    ConnCase.build_conn() |> ConnCase.send_bearer(token) |> ConnCase.send_csrf(token) |> ConnCase.json_post(path, body)
  end

  def claim_row(instance_id, worktree_id) do
    from(c in "worktree_claims",
      where: c.instance_id == type(^instance_id, :binary_id) and c.worktree_id == type(^worktree_id, :binary_id),
      select: %{
        owner_run_id: c.owner_run_id,
        owner_fence: c.owner_fence,
        active_switch_id: c.active_switch_id,
        fenced_until_stop_of_run_id: c.fenced_until_stop_of_run_id,
        lock_version: c.lock_version
      }
    )
    |> Repo.one()
    |> case do
      nil ->
        nil

      row ->
        %{
          row
          | owner_run_id: UUID.string(row.owner_run_id),
            active_switch_id: UUID.string(row.active_switch_id),
            fenced_until_stop_of_run_id: UUID.string(row.fenced_until_stop_of_run_id)
        }
    end
  end

  def run_row(run_id) do
    from(r in "runs",
      where: r.id == type(^run_id, :binary_id),
      select: %{
        id: r.id,
        claim_id: r.claim_id,
        state: r.state,
        harness_session_id: r.harness_session_id,
        terminal_transition_id: r.terminal_transition_id,
        active_turn_id: r.active_turn_id,
        last_turn_id: r.last_turn_id,
        admission_worktree_id: r.admission_worktree_id,
        admission_local_worktree_id: r.admission_local_worktree_id
      }
    )
    |> Repo.one!()
    |> Map.update!(:id, &UUID.string/1)
    |> Map.update!(:claim_id, &UUID.string/1)
    |> Map.update!(:admission_worktree_id, &UUID.string/1)
  end

  def lease_row(run_id) do
    from(l in "leases",
      where: l.run_id == type(^run_id, :binary_id),
      select: %{claim_id: l.claim_id, lease_token_sha256: l.lease_token_sha256, expires_at: l.expires_at}
    )
    |> Repo.one!()
    |> Map.update!(:claim_id, &UUID.string/1)
  end

  def stop_rows(run_id) do
    Repo.all(
      from(s in "run_stops",
        where: s.run_id == type(^run_id, :binary_id),
        select: %{
          run_id: s.run_id,
          launch_id: s.launch_id,
          worktree_id: s.worktree_id,
          fence: s.fence,
          stop_proof: s.stop_proof,
          proof_sha256: s.proof_sha256
        }
      )
    )
  end

  def claim_count(instance_id, worktree_id) do
    Repo.aggregate(
      from(c in "worktree_claims",
        where: c.instance_id == type(^instance_id, :binary_id) and c.worktree_id == type(^worktree_id, :binary_id)
      ),
      :count
    )
  end

  def assert_ok!({:ok, value}, _label), do: value
  def assert_ok!(other, label), do: raise("#{label} failed: #{inspect(other)}")
end
