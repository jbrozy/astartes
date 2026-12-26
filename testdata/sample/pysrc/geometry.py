"""Shapes with same-named methods to exercise type-aware call resolution."""


class Shape:
    """Base shape."""

    def area(self) -> float:
        return 0.0

    def describe(self) -> str:
        return "shape with area %f" % self.area()


class Square(Shape):
    def __init__(self, side: float):
        self.side = side

    def area(self) -> float:
        return self.side * self.side


class Report:
    """Collects shapes; has an unrelated area() of its own."""

    def __init__(self):
        self.items = []

    def area(self) -> float:
        return float(len(self.items))

    def add(self, shape: Shape) -> None:
        self.items.append(shape)


def total(side: float) -> float:
    r = Report()
    sq = Square(side)
    r.add(sq)
    return sq.area() + r.area()
