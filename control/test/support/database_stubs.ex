defmodule SymmetryControl.TokenServer do
  @moduledoc """
  Programmable loopback HTTP token endpoint for database auth providers.

      server = TokenServer.start!(token: "t1", expires_in: 60)
      TokenServer.update(server, status: 500)
      TokenServer.requests(server)   # oldest first: %{method, path, query, headers, body}

  Options: `:status`, `:token`, `:expires_in`, `:expires_on`, `:redirect_to`, and
  `:on_request` (a fun run in the server process before replying, to gate it).
  Started under the test supervisor, so it stops with the test.
  """

  @behaviour Plug

  import Plug.Conn

  @defaults %{status: 200, token: "token", expires_in: 3_600, expires_on: nil, redirect_to: nil, on_request: nil}

  def start!(opts \\ []) do
    state = Map.merge(@defaults, Map.new(opts))

    agent =
      ExUnit.Callbacks.start_supervised!(%{
        id: make_ref(),
        start: {Agent, :start_link, [fn -> Map.put(state, :requests, []) end]}
      })

    server =
      ExUnit.Callbacks.start_supervised!(
        {Bandit, plug: {__MODULE__, agent}, ip: {127, 0, 0, 1}, port: 0, startup_log: false},
        id: make_ref()
      )

    {:ok, {_, port}} = ThousandIsland.listener_info(server)
    %{agent: agent, url: "http://127.0.0.1:#{port}"}
  end

  def update(%{agent: agent}, changes), do: Agent.update(agent, &Map.merge(&1, Map.new(changes)))
  def requests(%{agent: agent}), do: Agent.get(agent, &Enum.reverse(&1.requests))

  @impl Plug
  def init(agent), do: agent

  @impl Plug
  def call(conn, agent) do
    {:ok, body, conn} = read_body(conn)

    request = %{
      method: conn.method,
      path: conn.request_path,
      query: conn.query_string,
      headers: Map.new(conn.req_headers),
      body: body
    }

    state = Agent.get_and_update(agent, &{&1, %{&1 | requests: [request | &1.requests]}})
    if state.on_request, do: state.on_request.(request)
    reply(conn, state)
  end

  defp reply(conn, %{redirect_to: location}) when is_binary(location),
    do: conn |> put_resp_header("location", location) |> send_resp(302, "")

  defp reply(conn, %{status: 200} = state) do
    payload =
      for {key, value} <- [access_token: state.token, expires_in: state.expires_in, expires_on: state.expires_on],
          value != nil,
          into: %{},
          do: {key, value}

    send_resp(conn, 200, Jason.encode!(payload))
  end

  defp reply(conn, %{status: status}), do: send_resp(conn, status, ~s({"error":"denied"}))
end

defmodule SymmetryControl.PgTlsStub do
  @moduledoc """
  Loopback server speaking only the PostgreSQL SSLRequest handshake.

  `start!(reply: :plain)` answers `N`; `start!(cert: path, key: path)` answers `S`
  and upgrades. The test process receives `{:sni, name}`, `{:ssl_handshake, result}`
  and `{:startup, first_8_bytes}` (a client that skipped SSLRequest).
  """

  @ssl_request <<8::32, 80_877_103::32>>

  def start!(opts) do
    {:ok, listen} = :gen_tcp.listen(0, [:binary, active: false, reuseaddr: true, ip: {127, 0, 0, 1}])
    {:ok, port} = :inet.port(listen)
    parent = self()

    # The acceptor is linked to the test process, which closes the listen socket on exit.
    spawn_link(fn -> accept(listen, parent, opts) end)
    %{port: port}
  end

  defp accept(listen, parent, opts) do
    with {:ok, socket} <- :gen_tcp.accept(listen) do
      serve(socket, parent, opts)
      accept(listen, parent, opts)
    end
  end

  defp serve(socket, parent, opts) do
    case :gen_tcp.recv(socket, 8, 5_000) do
      {:ok, @ssl_request} -> reply(socket, parent, Keyword.get(opts, :reply, :ssl), opts)
      {:ok, other} -> send(parent, {:startup, other})
      {:error, _} -> :ok
    end

    :gen_tcp.close(socket)
  end

  defp reply(socket, parent, :plain, _opts) do
    :gen_tcp.send(socket, "N")

    case :gen_tcp.recv(socket, 8, 1_000) do
      {:ok, header} -> send(parent, {:startup, header})
      {:error, _} -> :ok
    end
  end

  defp reply(socket, parent, :ssl, opts) do
    :gen_tcp.send(socket, "S")

    result =
      :ssl.handshake(
        socket,
        [
          certfile: Keyword.fetch!(opts, :cert),
          keyfile: Keyword.fetch!(opts, :key),
          verify: :verify_none,
          sni_fun: fn name ->
            send(parent, {:sni, to_string(name)})
            :undefined
          end
        ],
        5_000
      )

    send(parent, {:ssl_handshake, result})
    with {:ok, tls} <- result, do: :ssl.close(tls)
  end
end

defmodule SymmetryControl.TlsCerts do
  @moduledoc """
  Throwaway certificates from the `openssl` CLI, built once per test run.

  Returns `%{trusted_ca:, untrusted_ca:, server: %{cert, key}, mismatched: %{cert, key}}`
  (paths). `server` covers `localhost` and `127.0.0.1`; `mismatched` neither.
  """

  def get do
    case :persistent_term.get(__MODULE__, nil) do
      nil ->
        certs = :global.trans({__MODULE__, self()}, fn -> :persistent_term.get(__MODULE__, nil) || build!() end)
        :persistent_term.put(__MODULE__, certs)
        certs

      certs ->
        certs
    end
  end

  defp build! do
    dir = Path.join(System.tmp_dir!(), "symmetry-tls-#{System.os_time()}")
    File.mkdir_p!(dir)
    ExUnit.after_suite(fn _ -> File.rm_rf!(dir) end)
    trusted = authority!(dir, "trusted-ca")

    %{
      trusted_ca: trusted.cert,
      untrusted_ca: authority!(dir, "untrusted-ca").cert,
      server: leaf!(dir, "server", trusted, "DNS:localhost,IP:127.0.0.1"),
      mismatched: leaf!(dir, "mismatched", trusted, "DNS:not-the-database.invalid")
    }
  end

  defp authority!(dir, name) do
    request!(dir, name, [
      "-addext",
      "basicConstraints=critical,CA:TRUE",
      "-addext",
      "keyUsage=critical,keyCertSign,cRLSign"
    ])
  end

  defp leaf!(dir, name, authority, san) do
    request!(dir, name, [
      "-CA",
      authority.cert,
      "-CAkey",
      authority.key,
      "-addext",
      "basicConstraints=critical,CA:FALSE",
      "-addext",
      "extendedKeyUsage=serverAuth",
      "-addext",
      "subjectAltName=#{san}"
    ])
  end

  # EC keys keep generation and handshakes fast.
  defp request!(dir, name, extra) do
    paths = %{cert: Path.join(dir, name <> ".crt"), key: Path.join(dir, name <> ".key")}

    args =
      ~w(req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 2 -sha256) ++
        ["-subj", "/CN=#{name}", "-keyout", paths.key, "-out", paths.cert] ++ extra

    {output, status} = System.cmd("openssl", args, stderr_to_stdout: true)
    status == 0 || raise "openssl failed: #{output}"
    paths
  end
end

defmodule SymmetryControl.ProbeRepo do
  @moduledoc "A second Repo with its own real connections, for release, rotation and isolation checks."
  use Ecto.Repo, otp_app: :symmetry_control, adapter: Ecto.Adapters.Postgres
end
