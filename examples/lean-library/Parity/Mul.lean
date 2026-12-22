module

public import Parity.Basic

namespace Parity

public theorem Even.mul {m : Nat} (hm : Even m) (n : Nat) : Even (m * n) := by
  obtain ⟨a, rfl⟩ := hm
  exact ⟨a * n, Nat.mul_assoc 2 a n⟩

end Parity
