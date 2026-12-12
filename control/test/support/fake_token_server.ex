defmodule SymmetryControl.TestSupport.FakeTokenServer do
  @moduledoc false

  import Plug.Conn

  def start(options \\ []) do
    {:ok, agent} = Agent.start_link(fn -> Map.merge(default_state(), Map.new(options)) end)
    {:ok, server} = Bandit.start_link(plug: {__MODULE__, agent: agent}, ip: {127, 0, 0, 1}, port: 0)
    {:ok, info} = ThousandIsland.listener_info(server)

    %{agent: agent, server: server, port: elem(info, 1)}
  end

  def state(%{agent: agent}), do: Agent.get(agent, & &1)

  def update(%{agent: agent}, fun) when is_function(fun, 1), do: Agent.update(agent, fun)

  def init(options), do: options

  def call(conn, options) do
    agent = Keyword.fetch!(options, :agent)
    {:ok, body, conn} = read_body(conn)

    state =
      Agent.get_and_update(agent, fn state ->
        updated = %{
          state
          | hits: state.hits + 1,
            last_path: conn.request_path,
            last_query: conn.query_string,
            last_body: body,
            last_headers: conn.req_headers
        }

        {updated, updated}
      end)

    if is_function(state.on_request, 1), do: state.on_request.(state)

    respond(conn, state)
  end

  defp respond(conn, %{status: status, redirect_to: location}) when status in 300..399 and is_binary(location) do
    conn
    |> put_resp_header("location", location)
    |> send_resp(status, "")
  end

  defp respond(conn, %{status: status}) when status != 200 do
    send_resp(conn, status, Jason.encode!(%{"error" => "denied"}))
  end

  defp respond(conn, state) do
    payload =
      %{"access_token" => state.token}
      |> maybe_put("expires_in", state.expires_in)
      |> maybe_put("expires_on", state.expires_on)

    send_resp(conn, 200, Jason.encode!(payload))
  end

  defp maybe_put(map, _key, nil), do: map
  defp maybe_put(map, key, value), do: Map.put(map, key, value)

  defp default_state do
    %{
      status: 200,
      redirect_to: nil,
      on_request: nil,
      token: "token-default",
      expires_in: 3_600,
      expires_on: nil,
      hits: 0,
      last_path: nil,
      last_query: "",
      last_body: "",
      last_headers: []
    }
  end
end
