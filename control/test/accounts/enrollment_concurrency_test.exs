defmodule SymmetryControl.Accounts.EnrollmentConcurrencyTest do
  @moduledoc "Needs two real connections: the proof deadline is re-read after waiting on the instance row lock."
  use SymmetryControl.ConcurrencyCase

  alias SymmetryControl.Accounts
  alias SymmetryControl.EntraStub

  test "a proof that expires while blocked on the instance lock rolls back entirely" do
    user = Fixtures.user()
    instance = Fixtures.enroll(user)
    receipts = count("enrollment_receipts")

    holder =
      hold!(fn ->
        Repo.one!(from i in Accounts.Instance, where: i.id == ^instance.id, lock: "FOR UPDATE")
      end)

    World.freeze!()
    proof = EntraStub.enrollment_token(%{"tid" => user.entra_tid, "oid" => user.entra_oid})

    attrs = Fixtures.instance_attrs(machine_fingerprint: instance.record.machine_fingerprint)
    enroller = Task.async(fn -> Accounts.enroll_instance(proof, attrs) end)
    wait_blocked_on!(holder)

    # Past the proof's 600 s lifetime and any clock skew; the blocked enroller reads this clock.
    World.advance!(3_600)
    release!(holder)

    assert {:error, {:entra, :token_expired}} = Task.await(enroller)
    assert {:ok, _} = Accounts.authenticate_instance(instance.token)
    assert count("enrollment_receipts") == receipts
  end
end
