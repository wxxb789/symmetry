defmodule SymmetryControlWeb.FleetChannelTest do
  use SymmetryControl.DataCase, async: false

  import Phoenix.ChannelTest
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Accounts
  alias SymmetryControl.Accounts.User
  alias SymmetryControl.Contracts
  alias SymmetryControl.Repo

  @endpoint SymmetryControlWeb.Endpoint

  setup do
    alice = user(%{"email" => "alice-fleet@example.com", "name" => "Alice Fleet"})
    project_id = project()
    {inst, inst_token} = instance(alice, %{hostname: "alice-fleet-dev"})
    task_id = task(project_id, alice, %{host_instance_id: inst.id})
    room_id = workroom(project_id, %{task_id: task_id})
    run = run(inst, alice, room_id, %{task_id: task_id})

    %{
      alice: alice,
      instance: inst,
      instance_token: inst_token,
      run: run
    }
  end

  test "R2-P2-10: FleetChannel admits user_session and instance_token for own team, rejects run_token, recall_mcp_token, and cross-team",
       ctx do
    # 1. Own-team :user_session joins cleanly
    {_sess, raw_session} = session_token(ctx.alice)
    {:ok, user_cred} = Accounts.authenticate_session(raw_session)
    {:ok, grant} = Accounts.create_ws_grant(user_cred)
    user_socket = connect_socket(grant.token)

    assert {:ok, reply, _user_chan} =
             Phoenix.ChannelTest.join(user_socket, "fleet:" <> ctx.alice.team_id, %{
               "protocol_version" => Contracts.protocol_version()
             })

    assert reply.team_id == ctx.alice.team_id

    # 2. Own-team :instance_token joins and populates Phoenix Presence
    inst_socket = connect_socket(ctx.instance_token)

    assert {:ok, _reply, _inst_chan} =
             Phoenix.ChannelTest.join(inst_socket, "fleet:" <> ctx.alice.team_id, %{
               "protocol_version" => Contracts.protocol_version()
             })

    assert_push "presence_state", %{}

    # 3. Lease-scoped :run_token is REJECTED with forbidden
    run_socket = connect_socket(ctx.run.run_token, %{"run_id" => ctx.run.run_id})

    assert {:error, %{error: "forbidden", retry: "never"}} =
             Phoenix.ChannelTest.join(run_socket, "fleet:" <> ctx.alice.team_id, %{
               "protocol_version" => Contracts.protocol_version()
             })

    # 4. Member-scoped :recall_mcp_token is REJECTED with forbidden
    {_recall_row, recall_token} = recall_token(ctx.alice, ctx.instance)
    recall_socket = connect_socket(recall_token)

    assert {:error, %{error: "forbidden", retry: "never"}} =
             Phoenix.ChannelTest.join(recall_socket, "fleet:" <> ctx.alice.team_id, %{
               "protocol_version" => Contracts.protocol_version()
             })

    # 5. Cross-team :user_session and :instance_token are REJECTED with forbidden
    other_team_id = Ecto.UUID.generate()
    now = DateTime.utc_now()

    Repo.insert_all("teams", [
      %{
        id: Ecto.UUID.dump!(other_team_id),
        slug: "other-fleet-team-#{System.unique_integer([:positive])}",
        name: "Other Fleet Team",
        allowed_tenant_ids: ["88888888-8888-8888-8888-888888888888"],
        inserted_at: now,
        updated_at: now
      }
    ])

    outsider =
      Repo.insert!(%User{
        team_id: other_team_id,
        entra_tid: "88888888-8888-8888-8888-888888888888",
        entra_oid: Ecto.UUID.generate(),
        email: "outsider-fleet@other.example",
        display_name: "Outsider",
        group_verified_at: now
      })

    {_os, outsider_sess} = session_token(outsider)
    {:ok, outsider_cred} = Accounts.authenticate_session(outsider_sess)
    {:ok, outsider_grant} = Accounts.create_ws_grant(outsider_cred)
    {_out_inst, out_inst_token} = instance(outsider, %{hostname: "outsider-host"})

    assert {:error, %{error: "forbidden", retry: "never"}} =
             Phoenix.ChannelTest.join(connect_socket(outsider_grant.token), "fleet:" <> ctx.alice.team_id, %{
               "protocol_version" => Contracts.protocol_version()
             })

    assert {:error, %{error: "forbidden", retry: "never"}} =
             Phoenix.ChannelTest.join(connect_socket(out_inst_token), "fleet:" <> ctx.alice.team_id, %{
               "protocol_version" => Contracts.protocol_version()
             })

    # 6. Revoked instance fails transport revalidation with a catalogued envelope (regression check)
    :ok = Accounts.revoke_instance(ctx.instance.id, ctx.alice.id)

    assert {:error, %{error: "unauthorized", retry: "never"}} =
             Phoenix.ChannelTest.join(inst_socket, "fleet:" <> ctx.alice.team_id, %{
               "protocol_version" => Contracts.protocol_version()
             })
  end

  defp connect_socket(token, params \\ %{}) do
    {:ok, socket} =
      Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, params, connect_info: %{auth_token: token})

    socket
  end
end
