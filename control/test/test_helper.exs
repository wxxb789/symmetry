alias Ecto.Adapters.SQL.Sandbox
alias SymmetryControl.Repo

ExUnit.start(capture_log: true, assert_receive_timeout: 5_000)

SymmetryControlWeb.Protocol.warm!()
SymmetryControl.EntraStub.start!()
Sandbox.mode(Repo, :manual)

# The default team is committed once: created inside sandbox transactions, its unique
# slug would make async tests queue behind each other.
Sandbox.unboxed_run(Repo, fn ->
  SymmetryControl.Db.reset!()
  SymmetryControl.Accounts.ensure_team!()
end)
