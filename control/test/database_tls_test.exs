defmodule SymmetryControl.DatabaseTlsTest do
  use ExUnit.Case, async: false

  import ExUnit.CaptureLog

  alias SymmetryControl.DatabaseConfig
  alias SymmetryControl.DatabaseConnection
  alias SymmetryControl.TestSupport.SslRequestServer
  alias SymmetryControl.TestSupport.TlsFixtures

  @password "db-tls-password"

  setup do
    %{certificates: TlsFixtures.certificates()}
  end

  test "verify-full sends DNS SNI and accepts a matching CA and hostname", %{certificates: certs} do
    server = SslRequestServer.start(certs.server.cert, certs.server.key, accepts: 1)
    on_exit(fn -> SslRequestServer.stop(server) end)

    options = resolved(server.port, "localhost", "verify-full", certs.trusted_ca)

    assert {:ok, _socket} = handshake(server.port, options[:ssl])
    assert_receive {:sni, "localhost"}, 1_000
    assert {:ok, _ssl_socket} = await_handshake(server)
  end

  test "verify-full omits SNI for IP literals and verifies the certificate IP SAN", %{certificates: certs} do
    server = SslRequestServer.start(certs.server.cert, certs.server.key, accepts: 1)
    on_exit(fn -> SslRequestServer.stop(server) end)

    options = resolved(server.port, "127.0.0.1", "verify-full", certs.trusted_ca)
    assert options[:ssl][:server_name_indication] == :disable

    assert {:ok, _socket} = handshake(server.port, options[:ssl])
    refute_receive {:sni, _name}, 100
    assert {:ok, _ssl_socket} = await_handshake(server)
  end

  test "verify-full rejects a certificate for another IP SAN without SNI", %{certificates: certs} do
    server = SslRequestServer.start(certs.server.cert, certs.server.key, accepts: 1)
    on_exit(fn -> SslRequestServer.stop(server) end)

    options = resolved(server.port, "127.0.0.2", "verify-full", certs.trusted_ca)
    assert options[:ssl][:server_name_indication] == :disable

    assert {:error, _reason} = handshake(server.port, options[:ssl])
    refute_receive {:sni, _name}, 100
    assert {:error, _reason} = await_handshake(server)
  end

  test "verify-full rejects a certificate for another hostname", %{certificates: certs} do
    server = SslRequestServer.start(certs.mismatched.cert, certs.mismatched.key, accepts: 1)
    on_exit(fn -> SslRequestServer.stop(server) end)

    options = resolved(server.port, "127.0.0.1", "verify-full", certs.trusted_ca)
    assert {:error, _reason} = handshake(server.port, options[:ssl])
    assert {:error, _reason} = await_handshake(server)
  end

  test "verify-ca accepts a mismatched certificate because hostname verification is disabled", %{certificates: certs} do
    server = SslRequestServer.start(certs.mismatched.cert, certs.mismatched.key, accepts: 1)
    on_exit(fn -> SslRequestServer.stop(server) end)

    options = resolved(server.port, "127.0.0.1", "verify-ca", certs.trusted_ca)
    assert options[:ssl][:server_name_indication] == :disable
    assert {:ok, _socket} = handshake(server.port, options[:ssl])
    refute_receive {:sni, _name}, 100
    assert {:ok, _ssl_socket} = await_handshake(server)
  end

  test "verify-ca keeps DNS SNI while ignoring the certificate hostname", %{certificates: certs} do
    server = SslRequestServer.start(certs.mismatched.cert, certs.mismatched.key, accepts: 1)
    on_exit(fn -> SslRequestServer.stop(server) end)

    options = resolved(server.port, "localhost", "verify-ca", certs.trusted_ca)
    assert options[:ssl][:server_name_indication] == ~c"localhost"

    assert {:ok, _socket} = handshake(server.port, options[:ssl])
    assert_receive {:sni, "localhost"}, 1_000
    assert {:ok, _ssl_socket} = await_handshake(server)
  end

  test "verify-ca and verify-full reject an untrusted CA", %{certificates: certs} do
    for mode <- ["verify-ca", "verify-full"] do
      server = SslRequestServer.start(certs.server.cert, certs.server.key, accepts: 1)
      on_exit(fn -> SslRequestServer.stop(server) end)

      options = resolved(server.port, "127.0.0.1", mode, certs.untrusted_ca)
      assert {:error, _reason} = handshake(server.port, options[:ssl])
      assert {:error, _reason} = await_handshake(server)
    end
  end

  test "require accepts an untrusted CA without verification", %{certificates: certs} do
    server = SslRequestServer.start(certs.mismatched.cert, certs.mismatched.key, accepts: 1)
    on_exit(fn -> SslRequestServer.stop(server) end)

    options = resolved(server.port, "127.0.0.1", "require", nil)
    assert {:ok, _socket} = handshake(server.port, options[:ssl])
    assert {:ok, _ssl_socket} = await_handshake(server)
  end

  test "prefer falls back to plaintext only when the server answers N", %{certificates: certs} do
    plain = SslRequestServer.start(certs.server.cert, certs.server.key, reply: :plain, accepts: 1)
    on_exit(fn -> SslRequestServer.stop(plain) end)

    plain_options =
      resolved(plain.port, "127.0.0.1", "prefer", nil) ++
        [connect_timeout: 5_000, socket_options: [:inet]]

    updated =
      DatabaseConnection.configure(plain_options, %{
        tls: %{mode: :prefer, hostname: "127.0.0.1", port: plain.port},
        auth: :static
      })

    assert updated[:ssl] == false

    tls = SslRequestServer.start(certs.server.cert, certs.server.key, reply: :ssl, accepts: 2)
    on_exit(fn -> SslRequestServer.stop(tls) end)

    tls_options =
      resolved(tls.port, "127.0.0.1", "prefer", nil) ++
        [connect_timeout: 5_000, socket_options: [:inet]]

    kept =
      DatabaseConnection.configure(tls_options, %{
        tls: %{mode: :prefer, hostname: "127.0.0.1", port: tls.port},
        auth: :static
      })

    assert kept[:ssl] == [verify: :verify_none]
  end

  test "Postgrex performs the SSLRequest handshake with verify-full options", %{certificates: certs} do
    server = SslRequestServer.start(certs.server.cert, certs.server.key, accepts: 4)
    on_exit(fn -> SslRequestServer.stop(server) end)

    options = resolved(server.port, "127.0.0.1", "verify-full", certs.trusted_ca)

    {:ok, pool} = Postgrex.start_link(Keyword.put(options, :pool_size, 1))
    assert {:ok, _ssl_socket} = await_handshake(server)
    Supervisor.stop(pool)
  end

  test "Postgrex rejects a mismatched hostname and keeps diagnostics secret-free", %{certificates: certs} do
    server = SslRequestServer.start(certs.mismatched.cert, certs.mismatched.key, accepts: 4)
    on_exit(fn -> SslRequestServer.stop(server) end)

    options = resolved(server.port, "127.0.0.1", "verify-full", certs.trusted_ca)

    log =
      capture_log(fn ->
        {:ok, pool} = Postgrex.start_link(Keyword.put(options, :pool_size, 1))
        assert {:error, _reason} = await_handshake(server)
        Supervisor.stop(pool)
      end)

    assert log != ""
    refute log =~ @password
  end

  test "disable never sends an SSLRequest", %{certificates: certs} do
    server = SslRequestServer.start(certs.server.cert, certs.server.key, reply: :plain, accepts: 4)
    on_exit(fn -> SslRequestServer.stop(server) end)

    options = resolved(server.port, "127.0.0.1", "disable", nil)
    refute Keyword.has_key?(options, :ssl)

    {:ok, pool} = Postgrex.start_link(Keyword.put(options, :pool_size, 1))
    assert_receive {:startup, <<_length::32, _protocol::32>>}, 5_000
    Supervisor.stop(pool)
  end

  test "missing CA bundles and invalid modes fail before any connection", %{certificates: certs} do
    assert_raise DatabaseConfig.Error, ~r/PGSSLROOTCERT/, fn ->
      resolved(5432, "127.0.0.1", "verify-full", Path.join(certs.directory, "absent.pem"))
    end

    assert_raise DatabaseConfig.Error, ~r/PGSSLMODE "sideways" is invalid/, fn ->
      resolved(5432, "127.0.0.1", "sideways", nil)
    end
  end

  defp resolved(port, host, mode, ca) do
    environment = %{
      "DATABASE_URL" => "postgresql://symmetry:#{@password}@#{host}:#{port}/postgres",
      "PGSSLMODE" => mode
    }

    environment = if is_binary(ca), do: Map.put(environment, "PGSSLROOTCERT", ca), else: environment

    DatabaseConfig.repo_options(environment, :prod)
  end

  defp handshake(port, ssl_options) do
    {:ok, socket} = :gen_tcp.connect(~c"127.0.0.1", port, [:binary, active: false], 5_000)
    :ok = :gen_tcp.send(socket, <<8::32, 80_877_103::32>>)
    {:ok, <<?S>>} = :gen_tcp.recv(socket, 1, 5_000)
    :ssl.connect(socket, ssl_options, 5_000)
  end

  defp await_handshake(server, timeout \\ 5_000) do
    receive do
      {:ssl_handshake, result} -> result
      {:startup, _header} -> flunk("expected an SSLRequest on port #{server.port}, got a plaintext startup packet")
    after
      timeout -> flunk("no TLS handshake reached the loopback server on port #{server.port}")
    end
  end
end
