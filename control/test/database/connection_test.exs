defmodule SymmetryControl.DatabaseConnectionTest do
  @moduledoc "The before-connect hook: TLS preference, then the provider's password."
  use ExUnit.Case, async: true

  alias SymmetryControl.DatabaseAuth.Error
  alias SymmetryControl.DatabaseConnection
  alias SymmetryControl.PgTlsStub
  alias SymmetryControl.TlsCerts
  alias SymmetryControl.TokenServer

  @options [hostname: "db.internal", port: 5432, username: "symmetry", ssl: [verify: :verify_none]]

  defp prefer(port), do: %{tls: %{mode: :prefer, hostname: "127.0.0.1", port: port}, auth: :static}

  test "prefer downgrades to plaintext only when the server declines TLS" do
    declines = PgTlsStub.start!(reply: :plain)
    assert DatabaseConnection.configure(@options, prefer(declines.port))[:ssl] == false

    certs = TlsCerts.get()
    offers = PgTlsStub.start!(cert: certs.server.cert, key: certs.server.key)
    assert DatabaseConnection.configure(@options, prefer(offers.port)) == @options

    # An unreachable server proves nothing, so TLS stays on.
    assert DatabaseConnection.configure(@options, prefer(1)) == @options
  end

  test "every provider sets the password before connecting" do
    server = TokenServer.start!(token: "hooked-token")
    base = server.url <> "/#{System.unique_integer([:positive])}"
    file = Path.join(System.tmp_dir!(), "hook-token-#{System.unique_integer([:positive])}")
    File.write!(file, "file-token\n")
    on_exit(fn -> File.rm(file) end)

    providers = [
      {%{provider: :token_file, path: file}, "file-token"},
      {%{provider: :http, url: base}, "hooked-token"},
      {%{provider: :azure, federated_token_file: nil, imds_url: base}, "hooked-token"},
      {%{provider: :gcp, metadata_url: base, service_account: "default"}, "hooked-token"},
      {%{provider: :aws, region: "us-east-1", access_key_id: "AKIA", secret_access_key: "secret"},
       "db.internal:5432/?Action=connect"}
    ]

    for {auth, expected} <- providers do
      configured = DatabaseConnection.configure(@options, %{tls: nil, auth: auth})
      assert String.starts_with?(configured[:password], expected), "#{auth.provider}"
    end
  end

  test "a provider failure is an error that names neither credentials nor the URL" do
    auth = %{provider: :http, url: "http://user:s3cret-pw@127.0.0.1:1/token"}

    assert {:error, %Error{message: "token endpoint request failed"}} =
             DatabaseConnection.configure(@options, %{tls: nil, auth: auth})
  end
end
