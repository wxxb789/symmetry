defmodule SymmetryControlWeb.ChannelCase do
  @moduledoc """
  `SymmetryControl.DataCase` plus Phoenix channel testing.

      socket = connect_socket!(instance.token)
      {:ok, reply, socket} = join_workroom(socket, room_id)

  Users connect with `ws_grant/1`; run tokens need `%{"run_id" => id}` params.
  Channel processes read the test's `Clock` through `$callers`.
  """

  import Phoenix.ChannelTest

  alias SymmetryControl.Accounts
  alias SymmetryControl.Contracts

  @endpoint SymmetryControlWeb.Endpoint

  defmacro __using__(opts) do
    quote do
      use SymmetryControl.DataCase, unquote(opts)

      import Phoenix.ChannelTest
      import SymmetryControlWeb.ChannelCase

      @endpoint SymmetryControlWeb.Endpoint
    end
  end

  def ws_grant(%Accounts.Credential{} = session) do
    {:ok, %{token: token}} = Accounts.create_ws_grant(session)
    token
  end

  def connect_socket(token, params \\ %{}),
    do: connect(SymmetryControlWeb.UserSocket, params, connect_info: %{auth_token: token})

  def connect_socket!(token, params \\ %{}) do
    {:ok, socket} = connect_socket(token, params)
    socket
  end

  def join_workroom(socket, room_id, payload \\ %{}) do
    payload = Map.put_new(payload, "protocol_version", Contracts.protocol_version())
    subscribe_and_join(socket, "workroom:" <> room_id, payload)
  end
end
