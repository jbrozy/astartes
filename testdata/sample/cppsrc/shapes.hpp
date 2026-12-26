#pragma once
#include <memory>
#include <vector>
#include <mutex>

namespace geo {

/// Abstract shape interface.
class Shape {
public:
    virtual ~Shape() = default;
    /// Area of the shape.
    virtual double area() const = 0;
    virtual void accept(class ShapeVisitor &v) = 0;
};

class Circle : public Shape {
public:
    explicit Circle(double r) : r_(r) {}
    double area() const override { return 3.14159 * r_ * r_; }
    void accept(ShapeVisitor &v) override;
private:
    double r_;
};

template <typename T>
class Registry {
public:
    static Registry &instance() {
        static Registry inst;
        return inst;
    }
    void add(std::unique_ptr<T> item) {
        std::lock_guard<std::mutex> lock(mu_);
        items_.push_back(std::move(item));
    }
private:
    Registry() = default;
    std::mutex mu_;
    std::vector<std::unique_ptr<T>> items_;
};

std::unique_ptr<Shape> make_shape(const char *kind, double size);

} // namespace geo
