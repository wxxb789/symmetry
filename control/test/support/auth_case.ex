defmodule SymmetryControl.AuthCase do
  @moduledoc false

  import ExUnit.Callbacks, only: [on_exit: 1]

  defmacro __using__(opts) do
    quote do
      use SymmetryControl.ConnCase, unquote(opts)

      import SymmetryControl.AuthFixtures

      setup_all do
        SymmetryControl.AuthCase.setup_module_keys()
      end

      setup do
        start_supervised!({SymmetryControl.Accounts.EntraJwks, first_fetch_sync: true, time_interval: 60_000})
        :ok
      end
    end
  end

  def setup_module_keys do
    key = SymmetryControl.TestKeys.generate()

    {:ok, server} =
      Bandit.start_link(
        plug: {SymmetryControl.TestJwksPlug, %{"keys" => [key.jwk]}},
        port: 0,
        ip: {127, 0, 0, 1}
      )

    {:ok, {_address, port}} = ThousandIsland.listener_info(server)
    tenant = "11111111-2222-3333-4444-555555555555"
    client = "11111111-2222-3333-4444-555555555555"
    previous = Application.get_env(:symmetry_control, :entra)

    Application.put_env(:symmetry_control, :entra,
      tenant_id: tenant,
      allowed_tenant_ids: [],
      client_id: client,
      required_group_id: nil,
      clock_skew_seconds: 60,
      group_revalidation_seconds: 86_400,
      jwks_url: "http://127.0.0.1:#{port}/jwks",
      issuer: "https://login.microsoftonline.com/#{tenant}/v2.0"
    )

    :persistent_term.put({__MODULE__, :key}, key)
    :persistent_term.put({__MODULE__, :tenant}, tenant)
    :persistent_term.put({__MODULE__, :client}, client)

    on_exit(fn ->
      Application.put_env(:symmetry_control, :entra, previous)
      :persistent_term.erase({__MODULE__, :key})
      :persistent_term.erase({__MODULE__, :tenant})
      :persistent_term.erase({__MODULE__, :client})
      if Process.alive?(server), do: Supervisor.stop(server)
    end)

    {:ok, jwt: key, tenant: tenant, client: client}
  end

  def key, do: :persistent_term.get({__MODULE__, :key}, nil)
  def tenant, do: :persistent_term.get({__MODULE__, :tenant}, nil)
  def client, do: :persistent_term.get({__MODULE__, :client}, nil)
end
