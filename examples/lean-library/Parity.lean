module

public import Parity.Add
public import Parity.Mul

namespace Parity

public theorem Even.square_add {m n : Nat} (hm : Even m) (hn : Even n) :
    Even (m * m + n) :=
  (hm.mul m).add hn

end Parity
