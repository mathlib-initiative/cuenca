module

public import Parity.Basic

namespace Parity

public theorem Even.add {m n : Nat} (hm : Even m) (hn : Even n) : Even (m + n) := by
  obtain ⟨a, rfl⟩ := hm
  obtain ⟨b, rfl⟩ := hn
  exact ⟨a + b, (Nat.mul_add 2 a b).symm⟩

end Parity
