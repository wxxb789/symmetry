defmodule SymmetryControl.DatabaseTlsHandshakeTest do
  @moduledoc "The resolved ssl options against a real TLS handshake, and what Postgrex puts on the wire."
  use ExUnit.Case, async: true

  import ExUnit.CaptureLog

  alias SymmetryControl.DatabaseConfig
  alias SymmetryControl.PgTlsStub
  alias SymmetryControl.TlsCerts

  @moduletag :capture_log

  setup_all do
    %{certs: TlsCerts.get()}
  end

  defp stub(certs, leaf), do: PgTlsStub.start!(cert: certs[leaf].cert, key: certs[leaf].key).port

  defp options(mode, host, port, ca) do
    env = %{
      "PGHOST" => host,
      "PGPORT" => Integer.to_string(port),
      "PGDATABASE" => "control",
      "PGUSER" => "app",
      "PGPASSWORD" => "s3cret-pw",
      "PGSSLMODE" => mode
    }

    env = if ca, do: Map.put(env, "PGSSLROOTCERT", ca), else: env
    DatabaseConfig.repo_options(env, :dev)
  end

  defp handshake(port, ssl_options) do
    {:ok, socket} = :gen_tcp.connect({127, 0, 0, 1}, port, [:binary, active: false])
    :ok = :gen_tcp.send(socket, <<8::32, 80_877_103::32>>)
    {:ok, "S"} = :gen_tcp.recv(socket, 1, 5_000)

    case :ssl.connect(socket, ssl_options, 5_000) do
      {:ok, tls} ->
        :ssl.close(tls)
        :accepted

      {:error, _reason} ->
        :gen_tcp.close(socket)
        :rejected
    end
  end

  test "verification follows the mode, the host and the certificate authority", %{certs: certs} do
    ports = %{server: stub(certs, :server), mismatched: stub(certs, :mismatched)}

    cases = [
      {"verify-full", "localhost", :server, :trusted_ca, :accepted},
      {"verify-full", "127.0.0.1", :server, :trusted_ca, :accepted},
      {"verify-full", "wrong.invalid", :server, :trusted_ca, :rejected},
      {"verify-full", "127.0.0.2", :server, :trusted_ca, :rejected},
      {"verify-full", "localhost", :server, :untrusted_ca, :rejected},
      {"verify-ca", "wrong.invalid", :mismatched, :trusted_ca, :accepted},
      {"verify-ca", "127.0.0.1", :mismatched, :trusted_ca, :accepted},
      {"verify-ca", "localhost", :server, :untrusted_ca, :rejected},
      {"require", "wrong.invalid", :mismatched, nil, :accepted}
    ]

    for {mode, host, leaf, ca, expected} <- cases do
      ssl = options(mode, host, ports[leaf], ca && certs[ca])[:ssl]
      assert handshake(ports[leaf], ssl) == expected, "#{mode} #{host} #{leaf} #{ca}"
    end
  end

  test "verify-ca still sends the DNS name as SNI", %{certs: certs} do
    port = stub(certs, :server)
    assert handshake(port, options("verify-ca", "db.internal", port, certs.trusted_ca)[:ssl]) == :accepted
    assert_receive {:sni, "db.internal"}
  end

  # One connection attempt; the pool gives up instead of retrying.
  defp connect_once(options) do
    Process.flag(:trap_exit, true)
    {:ok, pool} = Postgrex.start_link(options ++ [backoff_type: :stop, max_restarts: 0, pool_size: 1])
    assert_receive {:EXIT, ^pool, _reason}, 5_000
  end

  test "Postgrex negotiates TLS and a hostname mismatch fails without logging the password", %{certs: certs} do
    port = stub(certs, :mismatched)
    options = options("verify-full", "localhost", port, certs.trusted_ca)

    log = capture_log(fn -> connect_once(options) end)

    assert_receive {:ssl_handshake, _result}
    refute_received {:startup, _}
    assert log =~ "DBConnection"
    refute log =~ "s3cret-pw"
  end

  test "with TLS disabled Postgrex opens with a plaintext startup message", %{certs: certs} do
    connect_once(options("disable", "localhost", stub(certs, :server), nil))

    assert_receive {:startup, <<_length::32, 3::16, 0::16>>}
    refute_received {:ssl_handshake, _}
  end
end
