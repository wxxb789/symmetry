ExUnit.start(exclude: [:skip])
ExUnit.configure(assert_receive_timeout: 1_000)

Ecto.Adapters.SQL.Sandbox.mode(SymmetryControl.Repo, :manual)
SymmetryControlWeb.Protocol.warm!()
