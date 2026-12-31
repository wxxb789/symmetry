defmodule SymmetryControl.EntraStub do
  @moduledoc """
  A suite-wide Microsoft Entra: one RSA key, one loopback JWKS endpoint and the
  matching `:entra` application env, all set up once by `test_helper.exs`.

  `id_token/1` (browser login) and `enrollment_token/1` (daemon enrollment) sign
  valid tokens; pass claim overrides to break them. `ensure_jwks!/0` keeps the
  production JWKS cache running across async tests. A test of the cache itself is
  `async: false`, calls `stop_jwks!/0` and starts its own `EntraJwks`.
  """

  @behaviour Plug

  alias SymmetryControl.Accounts.EntraJwks

  @tenant "11111111-2222-3333-4444-555555555555"
  @client "22222222-3333-4444-5555-666666666666"
  @kid "symmetry-test-key"
  @supervisor __MODULE__.Supervisor

  def tenant, do: @tenant
  def client, do: @client

  @doc false
  def start! do
    private = :public_key.generate_key({:rsa, 2048, 65_537})
    pem = :public_key.pem_encode([:public_key.pem_entry_encode(:RSAPrivateKey, private)])

    jwk = %{
      "kty" => "RSA",
      "kid" => @kid,
      "use" => "sig",
      "alg" => "RS256",
      "n" => private |> elem(2) |> encode_integer(),
      "e" => private |> elem(3) |> encode_integer()
    }

    :persistent_term.put(__MODULE__, %{signer: Joken.Signer.create("RS256", %{"pem" => pem}, %{"kid" => @kid}), jwk: jwk})

    {:ok, server} = Bandit.start_link(plug: __MODULE__, port: 0, ip: {127, 0, 0, 1}, startup_log: false)
    {:ok, {_address, port}} = ThousandIsland.listener_info(server)
    {:ok, _} = Supervisor.start_link([], strategy: :one_for_one, name: @supervisor)

    Application.put_env(:symmetry_control, :entra,
      tenant_id: @tenant,
      allowed_tenant_ids: [],
      client_id: @client,
      required_group_id: nil,
      clock_skew_seconds: 60,
      group_revalidation_seconds: 86_400,
      jwks_url: "http://127.0.0.1:#{port}/jwks",
      issuer: "https://login.microsoftonline.com/#{@tenant}/v2.0"
    )
  end

  def jwks, do: %{"keys" => [:persistent_term.get(__MODULE__).jwk]}

  def ensure_jwks! do
    if Process.whereis(EntraJwks) && EntraJwks.fresh?() do
      :ok
    else
      spec = {EntraJwks, first_fetch_sync: true}

      case Supervisor.start_child(@supervisor, spec) do
        {:ok, _} -> :ok
        {:error, {:already_started, _}} -> :ok
        {:error, :already_present} -> Supervisor.restart_child(@supervisor, EntraJwks) && :ok
      end

      # A concurrent caller may still be inside the first fetch.
      if EntraJwks.fresh?(), do: :ok, else: with({:ok, _} <- EntraJwks.force_refresh(), do: :ok)
    end
  end

  def stop_jwks! do
    _ = Supervisor.terminate_child(@supervisor, EntraJwks)
    _ = Supervisor.delete_child(@supervisor, EntraJwks)
    EntraJwks.reset_fetch_age()
  end

  def claims(overrides \\ %{}) do
    now = System.system_time(:second)

    Map.merge(
      %{
        "iss" => "https://login.microsoftonline.com/#{@tenant}/v2.0",
        "aud" => @client,
        "tid" => @tenant,
        "oid" => Ecto.UUID.generate(),
        "sub" => "subject-#{System.unique_integer([:positive])}",
        "ver" => "2.0",
        "iat" => now,
        "nbf" => now - 5,
        "exp" => now + 600,
        "email" => "member@example.com",
        "name" => "Member"
      },
      overrides
    )
  end

  def enrollment_claims(overrides \\ %{}),
    do: claims(Map.merge(%{"scp" => "Instance.Enroll", "azp" => @client, "idtyp" => "user"}, overrides))

  def sign(claims) do
    {:ok, token, _} = Joken.encode_and_sign(claims, :persistent_term.get(__MODULE__).signer)
    token
  end

  def id_token(overrides \\ %{}), do: sign(claims(overrides))
  def enrollment_token(overrides \\ %{}), do: sign(enrollment_claims(overrides))

  @impl Plug
  def init(opts), do: opts

  @impl Plug
  def call(conn, _opts) do
    conn
    |> Plug.Conn.put_resp_content_type("application/json")
    |> Plug.Conn.send_resp(200, Jason.encode!(jwks()))
  end

  defp encode_integer(integer), do: Base.url_encode64(:binary.encode_unsigned(integer), padding: false)
end
