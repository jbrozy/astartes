#include "shapes.hpp"
#include <stdexcept>
#include <cstring>

namespace geo {

void Circle::accept(ShapeVisitor &v) { v.visit(*this); }

/// Factory that builds shapes by name.
std::unique_ptr<Shape> make_shape(const char *kind, double size) {
    if (std::strcmp(kind, "circle") == 0) {
        return std::make_unique<Circle>(size);
    }
    throw std::invalid_argument("unknown shape");
}

}
